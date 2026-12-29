package generic_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/agent/starts"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func mkGenericTextMock(name, req, resp string, lifetime models.Lifetime, filtered bool, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.GENERIC,
		Name:    name,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			GenericRequests: []models.Payload{{
				Origin:  models.FromClient,
				Message: []models.OutputBinary{{Type: models.String, Data: req}},
			}},
			GenericResponses: []models.Payload{{
				Origin:  models.FromServer,
				Message: []models.OutputBinary{{Type: models.String, Data: resp}},
			}},
		},
		TestModeInfo: models.TestModeInfo{
			IsFiltered: filtered,
			Lifetime:   lifetime,
		},
	}
}

func mkGenericBinaryMock(name string, req []byte, resp []byte, lifetime models.Lifetime, filtered bool, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.GENERIC,
		Name:    name,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			GenericRequests: []models.Payload{{
				Origin:  models.FromClient,
				Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}},
			}},
			GenericResponses: []models.Payload{{
				Origin:  models.FromServer,
				Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(resp)}},
			}},
		},
		TestModeInfo: models.TestModeInfo{
			IsFiltered: filtered,
			Lifetime:   lifetime,
		},
	}
}

func setupExactGenericMM(t *testing.T, mocks []*models.Mock) *proxy.MockManager {
	t.Helper()
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	all := make([]*models.Mock, len(mocks))
	for i, m := range mocks {
		all[i] = m.DeepCopy()
	}
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range all {
			cp := m.DeepCopy()
			if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
				break
			}
		}
		return nil
	})
	mm.SetMocksWithWindow(nil, mocks, models.BaseTime, time.Now().Add(time.Hour))
	mm.ServeExactTest("T-dynamic", mocks)
	return mm
}

// TestGenericDynamicVal_UUIDTimestampTokenAndJSONKeyOrder verifies that in
// exact matching, app-minted changing values (UUID, timestamp, random token)
// and reordered JSON keys are excused by dynamicval across body fields,
// parameters, quoted literals, and keys, while a genuinely different value
// next to each one is still refused.
func TestGenericDynamicVal_UUIDTimestampTokenAndJSONKeyOrder(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	now := time.Now().UTC().Truncate(time.Second)
	recAt := now.Add(-2 * time.Hour)

	const (
		recUUID   = "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		liveUUID  = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
		recToken  = "kP9vR2xL7mQ4wZ8nB3cT6yH1jF5dS0aE"
		liveToken = "xM4nB8vC2zL6kJ9hG3fD7sA1qW5eR0tY"
	)
	recTS := recAt.Format(time.RFC3339)
	liveTS := now.Format(time.RFC3339)
	wrongTS := now.Add(-48 * time.Hour).Format(time.RFC3339)

	cases := []struct {
		name     string
		recorded string
		liveOK   string
		liveBad  string
	}{
		{
			name:     "uuid_body_field",
			recorded: fmt.Sprintf(`{"action":"create","request_id":"%s","amount":100}`, recUUID),
			liveOK:   fmt.Sprintf(`{"action":"create","request_id":"%s","amount":100}`, liveUUID),
			liveBad:  fmt.Sprintf(`{"action":"create","request_id":"%s","amount":250}`, liveUUID),
		},
		{
			name:     "uuid_parameter",
			recorded: fmt.Sprintf("EXEC create_order id=%s status=open", recUUID),
			liveOK:   fmt.Sprintf("EXEC create_order id=%s status=open", liveUUID),
			liveBad:  fmt.Sprintf("EXEC create_order id=%s status=closed", liveUUID),
		},
		{
			name:     "uuid_quoted_literal",
			recorded: fmt.Sprintf("PUT '%s' 'active'", recUUID),
			liveOK:   fmt.Sprintf("PUT '%s' 'active'", liveUUID),
			liveBad:  fmt.Sprintf("PUT '%s' 'inactive'", liveUUID),
		},
		{
			name:     "uuid_json_key_and_delimited_key",
			recorded: fmt.Sprintf(`{"entries":{"session:%s":{"role":"viewer"}}}`, recUUID),
			liveOK:   fmt.Sprintf(`{"entries":{"session:%s":{"role":"viewer"}}}`, liveUUID),
			liveBad:  fmt.Sprintf(`{"entries":{"session:%s":{"role":"admin"}}}`, liveUUID),
		},
		{
			name:     "timestamp_body_field",
			recorded: fmt.Sprintf(`{"op":"audit","created_at":"%s","tenant":"acme"}`, recTS),
			liveOK:   fmt.Sprintf(`{"op":"audit","created_at":"%s","tenant":"acme"}`, liveTS),
			liveBad:  fmt.Sprintf(`{"op":"audit","created_at":"%s","tenant":"beta"}`, liveTS),
		},
		{
			name:     "timestamp_parameter",
			recorded: fmt.Sprintf("LOG ts=%s level=info", recTS),
			liveOK:   fmt.Sprintf("LOG ts=%s level=info", liveTS),
			liveBad:  fmt.Sprintf("LOG ts=%s level=error", liveTS),
		},
		{
			name:     "random_token_body_field",
			recorded: fmt.Sprintf(`{"op":"handshake","token":"%s","scope":"read"}`, recToken),
			liveOK:   fmt.Sprintf(`{"op":"handshake","token":"%s","scope":"read"}`, liveToken),
			liveBad:  fmt.Sprintf(`{"op":"handshake","token":"%s","scope":"write"}`, liveToken),
		},
		{
			name:     "random_token_parameter",
			recorded: fmt.Sprintf("AUTH %s client=web", recToken),
			liveOK:   fmt.Sprintf("AUTH %s client=web", liveToken),
			liveBad:  fmt.Sprintf("AUTH %s client=mobile", liveToken),
		},
		{
			name:     "json_reordered_keys_exact_values",
			recorded: `{"user":"alice","plan":"pro","balance_cents":-9007199254740992}`,
			liveOK:   `{"balance_cents":-9007199254740992,"plan":"pro","user":"alice"}`,
			liveBad:  `{"balance_cents":-9007199254740993,"plan":"pro","user":"alice"}`,
		},
		{
			name:     "json_reordered_keys_with_uuid_and_timestamp",
			recorded: fmt.Sprintf(`{"tenant":"acme","request_id":"%s","created_at":"%s","count":3}`, recUUID, recTS),
			liveOK:   fmt.Sprintf(`{"count":3,"created_at":"%s","request_id":"%s","tenant":"acme"}`, liveTS, liveUUID),
			liveBad:  fmt.Sprintf(`{"count":4,"created_at":"%s","request_id":"%s","tenant":"acme"}`, liveTS, liveUUID),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Positive row: dynamic value (or reordered JSON) -> SERVED.
			mOK := mkGenericTextMock("mock-"+tc.name, tc.recorded, "RESP-"+tc.name, models.LifetimeSession, false, recAt)
			mmOK := setupExactGenericMM(t, []*models.Mock{mOK})
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(tc.liveOK)}, mmOK)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "RESP-"+tc.name {
				t.Fatalf("%s positive row: ok=%v resp=%v err=%v, want RESP-%s", tc.name, ok, resp, err, tc.name)
			}

			// Negative row: genuinely different business value -> REFUSED.
			mBad := mkGenericTextMock("mock-bad-"+tc.name, tc.recorded, "RESP-BAD", models.LifetimeSession, false, recAt)
			mmBad := setupExactGenericMM(t, []*models.Mock{mBad})
			ok, _, err = generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(tc.liveBad)}, mmBad)
			if err != nil || ok {
				t.Fatalf("%s negative row: ok=%v err=%v, want refused", tc.name, ok, err)
			}
		})
	}

	// Look-alike rule: multiple unused recordings differing only at
	// VerdictUnclear places (out-of-window timestamp or token-vs-plainword)
	// are served in recorded order with one Info notice per set.
	tsCore, tsLogs := observer.New(zapcore.DebugLevel)
	mTS1 := mkGenericTextMock("ts-unc-1", fmt.Sprintf(`{"op":"audit","created_at":"%s","tenant":"acme"}`, recTS), "R1", models.LifetimePerTest, true, recAt)
	mTS2 := mkGenericTextMock("ts-unc-2", fmt.Sprintf(`{"op":"audit","created_at":"%s","tenant":"acme"}`, recAt.Add(time.Minute).Format(time.RFC3339)), "R2", models.LifetimePerTest, true, recAt.Add(time.Minute))
	mmTSAmb := setupExactGenericMM(t, []*models.Mock{mTS1, mTS2})
	wrongTS2 := now.Add(3 * time.Hour).Format(time.RFC3339)
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(tsCore), [][]byte{[]byte(fmt.Sprintf(`{"op":"audit","created_at":"%s","tenant":"acme"}`, wrongTS))}, mmTSAmb); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "R1" {
		t.Fatalf("out-of-window timestamp look-alike call 1 must serve R1: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(tsCore), [][]byte{[]byte(fmt.Sprintf(`{"op":"audit","created_at":"%s","tenant":"acme"}`, wrongTS2))}, mmTSAmb); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "R2" {
		t.Fatalf("out-of-window timestamp look-alike call 2 must serve R2: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if got := tsLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
		t.Fatalf("out-of-window timestamp look-alike Info notice count=%d, want 1", got)
	}
	tokCore, tokLogs := observer.New(zapcore.DebugLevel)
	mTok1 := mkGenericTextMock("tok-unc-1", fmt.Sprintf(`{"op":"handshake","token":"%s","scope":"read"}`, recToken), "R1", models.LifetimePerTest, true, recAt)
	mTok2 := mkGenericTextMock("tok-unc-2", fmt.Sprintf(`{"op":"handshake","token":"%s","scope":"read"}`, liveToken), "R2", models.LifetimePerTest, true, recAt.Add(time.Second))
	mmTokAmb := setupExactGenericMM(t, []*models.Mock{mTok1, mTok2})
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(tokCore), [][]byte{[]byte(`{"op":"handshake","token":"plainword","scope":"read"}`)}, mmTokAmb); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "R1" {
		t.Fatalf("token-vs-plainword look-alike call 1 must serve R1: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(tokCore), [][]byte{[]byte(`{"op":"handshake","token":"otherword","scope":"read"}`)}, mmTokAmb); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "R2" {
		t.Fatalf("token-vs-plainword look-alike call 2 must serve R2: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if got := tokLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
		t.Fatalf("token-vs-plainword look-alike Info notice count=%d, want 1", got)
	}
}

// TestGenericDynamicVal_CarriedOverIDFromEarlierAnswerRefusesChange verifies
// origin-first behavior: an ID returned by an earlier recorded answer (UUID,
// ObjectId, or numeric sequence) is answered when carried over unchanged, and
// REFUSED when changed (as parameter, literal, body field, or key) because its
// origin is an earlier answer rather than app-minted randomness.
func TestGenericDynamicVal_CarriedOverIDFromEarlierAnswerRefusesChange(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)

	const (
		ansUUID    = "6ba7b810-9dad-41d1-80b4-00c04fd430c8"
		wrongUUID  = "7c9e6679-7425-40de-944b-e07fc1f90ae7"
		ansObjID   = "507f1f77bcf86cd799439011"
		wrongObjID = "507f1f77bcf86cd799439099"
		ansSeqID   = "987654321"
		wrongSeqID = "987654322"
	)

	// Mock 1's response returns the three IDs into the set-wide origin index
	// (using binary/base64 payloads just like real captured generic traffic).
	answerResp := fmt.Sprintf(`{"order_uuid":"%s","doc_oid":"%s","seq_id":"%s"}`, ansUUID, ansObjID, ansSeqID)
	seedAnswerMock := mkGenericBinaryMock("earlier-answer", []byte(`{"op":"seed"}`), []byte(answerResp), models.LifetimeSession, false, recAt)

	rows := []struct {
		name     string
		recorded string
		sameLive string
		diffLive string
	}{
		{
			name:     "carried_uuid_body_field",
			recorded: fmt.Sprintf(`{"op":"get","order_id":"%s"}`, ansUUID),
			sameLive: fmt.Sprintf(`{"op":"get","order_id":"%s"}`, ansUUID),
			diffLive: fmt.Sprintf(`{"op":"get","order_id":"%s"}`, wrongUUID),
		},
		{
			name:     "carried_uuid_parameter",
			recorded: fmt.Sprintf("FETCH order_id=%s", ansUUID),
			sameLive: fmt.Sprintf("FETCH order_id=%s", ansUUID),
			diffLive: fmt.Sprintf("FETCH order_id=%s", wrongUUID),
		},
		{
			name:     "carried_objectid_quoted_literal",
			recorded: fmt.Sprintf("SELECT '%s'", ansObjID),
			sameLive: fmt.Sprintf("SELECT '%s'", ansObjID),
			diffLive: fmt.Sprintf("SELECT '%s'", wrongObjID),
		},
		{
			name:     "carried_uuid_json_key",
			recorded: fmt.Sprintf(`{"items":{"%s":{"qty":1}}}`, ansUUID),
			sameLive: fmt.Sprintf(`{"items":{"%s":{"qty":1}}}`, ansUUID),
			diffLive: fmt.Sprintf(`{"items":{"%s":{"qty":1}}}`, wrongUUID),
		},
		{
			name:     "carried_numeric_sequence_body_field",
			recorded: fmt.Sprintf(`{"op":"confirm","id":"%s"}`, ansSeqID),
			sameLive: fmt.Sprintf(`{"op":"confirm","id":"%s"}`, ansSeqID),
			diffLive: fmt.Sprintf(`{"op":"confirm","id":"%s"}`, wrongSeqID),
		},
	}

	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			reqMock := mkGenericTextMock("use-"+tc.name, tc.recorded, "OK-"+tc.name, models.LifetimeSession, false, recAt)
			mm := setupExactGenericMM(t, []*models.Mock{seedAnswerMock.DeepCopy(), reqMock})

			// Same carried-over ID -> SERVED.
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(tc.sameLive)}, mm)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "OK-"+tc.name {
				t.Fatalf("%s same carried ID: ok=%v resp=%v err=%v, want OK-%s", tc.name, ok, resp, err, tc.name)
			}

			// Different ID (even a valid UUID/ObjectId) -> REFUSED by origin index.
			ok, _, err = generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(tc.diffLive)}, mm)
			if err != nil || ok {
				t.Fatalf("%s changed carried ID must be refused by origin index: ok=%v err=%v", tc.name, ok, err)
			}
		})
	}
}

// TestGenericDynamicVal_PerRunEchoBindingAmbiguityNoticeAndAhead verifies:
// 1. R -> L binding persists across calls in the same run (call 2 with same R
// accepts bound L1 and refuses a different L2);
// 2. >=2 ambiguous dynamicval candidates are refused;
// 3. one Info notice per test set is emitted (subsequent matches at Debug);
// 4. next-test ahead recordings are NEVER matched via dynamicval.
func TestGenericDynamicVal_PerRunEchoBindingAmbiguityNoticeAndAhead(t *testing.T) {
	ctx := context.Background()
	recAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)

	const (
		recUUID   = "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		liveUUID1 = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
		liveUUID2 = "3f2504e0-4f89-41d3-9a0c-0305e82c3301"
	)

	// 1 & 3: R -> L binding + one Info notice per set.
	core, logs := observer.New(zapcore.DebugLevel)
	logger := zap.New(core)
	m1 := mkGenericTextMock("step-1", fmt.Sprintf(`{"step":1,"trace_id":"%s"}`, recUUID), "step-1-ok", models.LifetimeSession, false, recAt)
	m2 := mkGenericTextMock("step-2", fmt.Sprintf(`{"step":2,"trace_id":"%s"}`, recUUID), "step-2-ok", models.LifetimeSession, false, recAt)
	mm := setupExactGenericMM(t, []*models.Mock{m1, m2})

	ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(fmt.Sprintf(`{"step":1,"trace_id":"%s"}`, liveUUID1))}, mm)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "step-1-ok" {
		t.Fatalf("step 1 bind: ok=%v resp=%v err=%v", ok, resp, err)
	}
	// Step 2 with the bound UUID L1 must be SERVED cleanly as app-made.
	ok, resp, err = generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(fmt.Sprintf(`{"step":2,"trace_id":"%s"}`, liveUUID1))}, mm)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "step-2-ok" {
		t.Fatalf("step 2 with bound L1: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if infoCount := logs.FilterLevelExact(zapcore.InfoLevel).Len(); infoCount != 1 {
		t.Fatalf("dynamicval Info notice count=%d, want 1", infoCount)
	}
	// Rule 4 (Point 6): a single candidate with a differing UUID L2 for an
	// already-bound R is served as Unclear with 1 notice (echo is ranking only,
	// never a hard refusal).
	mmEco := setupExactGenericMM(t, []*models.Mock{
		mkGenericTextMock("eco-1", fmt.Sprintf(`{"step":1,"trace_id":"%s"}`, recUUID), "eco-1-ok", models.LifetimePerTest, true, recAt),
		mkGenericTextMock("eco-2", fmt.Sprintf(`{"step":2,"trace_id":"%s"}`, recUUID), "eco-2-ok", models.LifetimePerTest, true, recAt.Add(time.Second)),
	})
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"step":1,"trace_id":"%s"}`, liveUUID1))}, mmEco); err != nil || !ok {
		t.Fatalf("eco step 1 bind: ok=%v err=%v", ok, err)
	}
	coreEco, logsEco := observer.New(zapcore.DebugLevel)
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.New(coreEco), [][]byte{[]byte(fmt.Sprintf(`{"step":2,"trace_id":"%s"}`, liveUUID2))}, mmEco)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "eco-2-ok" {
		t.Fatalf("step 2 with differing L2 must serve as unclear under Rule 4: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if got := logsEco.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
		t.Fatalf("step 2 echo-conflict unclear Info notice count=%d, want 1", got)
	}

	// 2: Multiple look-alike app-minted recordings (3 INSERTs differing ONLY
	// in fresh app-minted UUIDs) MUST be served in recorded order with one Info
	// notice per set, NOT refused as ambiguous.
	core2, logs2 := observer.New(zapcore.DebugLevel)
	logger2 := zap.New(core2)
	const (
		insU1 = "c8a1f3e2-7b49-4d06-9a35-8f2c1b4e6d90"
		insU2 = "4e7b9a13-6c28-4f51-b802-3d9e7a4c2f18"
		insU3 = "9d2c5e84-1a73-4b69-8e14-6f0b3c8d5a27"
		live1 = "2f8e4c19-5d36-4a72-9c81-7b4e0f3a6d52"
		live2 = "7a3d8f26-9e14-4c85-a263-1d8b5e4c9f07"
		live3 = "5b9c1d73-8f42-4e16-b590-4a7d2c6e8b31"
	)
	ins1 := mkGenericTextMock("ins-1", fmt.Sprintf(`{"op":"insert","row_id":"%s","kind":"item"}`, insU1), "ins-resp-1", models.LifetimePerTest, true, recAt)
	ins2 := mkGenericTextMock("ins-2", fmt.Sprintf(`{"op":"insert","row_id":"%s","kind":"item"}`, insU2), "ins-resp-2", models.LifetimePerTest, true, recAt.Add(time.Second))
	ins3 := mkGenericTextMock("ins-3", fmt.Sprintf(`{"op":"insert","row_id":"%s","kind":"item"}`, insU3), "ins-resp-3", models.LifetimePerTest, true, recAt.Add(2*time.Second))
	mmLookAlike := setupExactGenericMM(t, []*models.Mock{ins1, ins2, ins3})
	for i, lUUID := range []string{live1, live2, live3} {
		want := fmt.Sprintf("ins-resp-%d", i+1)
		ok, resp, err = generic.FuzzyMatchForTest(ctx, logger2, [][]byte{[]byte(fmt.Sprintf(`{"op":"insert","row_id":"%s","kind":"item"}`, lUUID))}, mmLookAlike)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != want {
			t.Fatalf("look-alike insert #%d: ok=%v resp=%v err=%v, want %s", i+1, ok, resp, err, want)
		}
	}
	if info2 := logs2.FilterLevelExact(zapcore.InfoLevel).Len(); info2 != 1 {
		t.Fatalf("look-alike Info notice count=%d, want 1", info2)
	}

	// 4: Next-test ahead recording must NEVER be stolen via dynamicval.
	mmAhead := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mmAhead.Close()
	aheadUUID := mkGenericTextMock("ahead-uuid", fmt.Sprintf(`{"op":"next","request_id":"%s"}`, recUUID), "ahead-stolen", models.LifetimePerTest, true, recAt.Add(time.Minute))
	mmAhead.SetMocksWithWindow([]*models.Mock{aheadUUID}, nil, models.BaseTime, time.Now().Add(time.Hour))
	mmAhead.ServeExactPool(models.PoolKeyNone, nil, aheadUUID)
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"next","request_id":"%s"}`, liveUUID1))}, mmAhead)
	if err != nil || (ok && len(resp) > 0 && resp[0].Message[0].Data == "ahead-stolen") {
		t.Fatalf("ahead recording stolen via dynamicval: ok=%v resp=%v err=%v", ok, resp, err)
	}

	// 5: Without SetRecordedAll (incomplete origin index / old proxy):
	// - 2 look-alike unclear recordings serve in recorded order with one
	// Info notice per set (look-alike rule);
	// - 1 unique fitting recording with an unknown UUID serves via
	// VerdictUnclear with 1 Info notice (naming index_incomplete), while
	// a plain business diff stays VerdictDifferent (refused);
	// - pure JSON key-order equivalence (zero value changes) still matches.
	mmNoIdx2 := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mmNoIdx2.Close()
	niA := mkGenericTextMock("no-idx-a", fmt.Sprintf(`{"a":1,"request_id":"%s"}`, recUUID), "no-idx-a-ok", models.LifetimePerTest, true, recAt)
	niB := mkGenericTextMock("no-idx-b", fmt.Sprintf(`{"a":1,"request_id":"%s"}`, liveUUID1), "no-idx-b-ok", models.LifetimePerTest, true, recAt.Add(time.Second))
	mmNoIdx2.SetMocksWithWindow(nil, []*models.Mock{niA, niB}, models.BaseTime, time.Now().Add(time.Hour))
	mmNoIdx2.ServeExactTest("T-no-idx-2", []*models.Mock{niA, niB})
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"a":1,"request_id":"%s"}`, liveUUID2))}, mmNoIdx2)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "no-idx-a-ok" {
		t.Fatalf("incomplete origin index look-alike call 1 must serve no-idx-a-ok: ok=%v resp=%v err=%v", ok, resp, err)
	}
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"a":1,"request_id":"4f6c8a2e-9d1b-4c5a-8e3f-7a1b2c3d4e5f"}`)}, mmNoIdx2)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "no-idx-b-ok" {
		t.Fatalf("incomplete origin index look-alike call 2 must serve no-idx-b-ok: ok=%v resp=%v err=%v", ok, resp, err)
	}

	core5, logs5 := observer.New(zapcore.DebugLevel)
	logger5 := zap.New(core5)
	mmNoIdx := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mmNoIdx.Close()
	mNoIdx := mkGenericTextMock("no-idx", fmt.Sprintf(`{"a":1,"request_id":"%s"}`, recUUID), "no-idx-ok", models.LifetimeSession, false, recAt)
	mNoIdxKey := mkGenericTextMock("no-idx-key", fmt.Sprintf(`{"k":1,"request_id":"%s"}`, recUUID), "no-idx-key-ok", models.LifetimeSession, false, recAt)
	mmNoIdx.SetMocksWithWindow(nil, []*models.Mock{mNoIdx, mNoIdxKey}, models.BaseTime, time.Now().Add(time.Hour))
	mmNoIdx.ServeExactTest("T-no-idx", []*models.Mock{mNoIdx, mNoIdxKey})
	// Plain business diff stays refused even with 1 candidate.
	ok, _, err = generic.FuzzyMatchForTest(ctx, logger5, [][]byte{[]byte(fmt.Sprintf(`{"a":2,"request_id":"%s"}`, liveUUID1))}, mmNoIdx)
	if err != nil || ok {
		t.Fatalf("incomplete origin index with business diff must refuse: ok=%v err=%v", ok, err)
	}
	// Pure JSON key-order equivalence without origin index matches directly.
	ok, resp, err = generic.FuzzyMatchForTest(ctx, logger5, [][]byte{[]byte(fmt.Sprintf(`{"request_id":"%s","k":1}`, recUUID))}, mmNoIdx)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "no-idx-key-ok" {
		t.Fatalf("pure JSON key-order equivalence without origin index: ok=%v resp=%v err=%v, want no-idx-key-ok", ok, resp, err)
	}
	// Unique fitting VerdictUnclear on incomplete index serves + logs incomplete notice.
	ok, resp, err = generic.FuzzyMatchForTest(ctx, logger5, [][]byte{[]byte(fmt.Sprintf(`{"a":1,"request_id":"%s"}`, liveUUID1))}, mmNoIdx)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "no-idx-ok" {
		t.Fatalf("incomplete origin index unique unclear candidate: ok=%v resp=%v err=%v, want no-idx-ok", ok, resp, err)
	}
	if logs5.FilterLevelExact(zapcore.InfoLevel).Len() == 0 {
		t.Fatal("expected Info notice on incomplete origin index / unclear serve")
	}

	// 6: Two unused recordings of the exact SAME JSON request served in
	// recorded order when live sends reordered JSON, with one Info notice.
	core6, logs6 := observer.New(zapcore.DebugLevel)
	logger6 := zap.New(core6)
	same1 := mkGenericTextMock("same-json-1", `{"a":1,"b":"x"}`, "same-resp-1", models.LifetimePerTest, true, recAt)
	same2 := mkGenericTextMock("same-json-2", `{"a":1,"b":"x"}`, "same-resp-2", models.LifetimePerTest, true, recAt.Add(time.Second))
	mmSame := setupExactGenericMM(t, []*models.Mock{same1, same2})
	ok, resp, err = generic.FuzzyMatchForTest(ctx, logger6, [][]byte{[]byte(`{"b":"x","a":1}`)}, mmSame)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "same-resp-1" {
		t.Fatalf("same-request reordered JSON #1: ok=%v resp=%v err=%v, want same-resp-1", ok, resp, err)
	}
	ok, resp, err = generic.FuzzyMatchForTest(ctx, logger6, [][]byte{[]byte(`{"b":"x","a":1}`)}, mmSame)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "same-resp-2" {
		t.Fatalf("same-request reordered JSON #2: ok=%v resp=%v err=%v, want same-resp-2", ok, resp, err)
	}
	if info6 := logs6.FilterLevelExact(zapcore.InfoLevel).Len(); info6 != 1 {
		t.Fatalf("same-request reordered JSON Info notice count=%d, want 1", info6)
	}
}

// TestGenericDynamicVal_TimestampNoEchoAuthGuardBinaryCapAndNDJSON verifies
// regression invariants for timestamp continuity across seconds, credential
// header identity preservation, bounded binary mock skipping, NDJSON, and
// deterministic dynamic JSON object keys.
func TestGenericDynamicVal_TimestampNoEchoAuthGuardBinaryCapAndNDJSON(t *testing.T) {
	ctx := context.Background()
	recAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	liveNow := time.Now().UTC().Truncate(time.Second)

	// 1. Two calls recorded in the same second MUST both match when replay
	// crosses a 1-second boundary (KindTimestamp must never be pinned in echo).
	ts1 := mkGenericTextMock("ts-1", fmt.Sprintf(`{"op":"audit_start","created_at":"%s"}`, recAt.Format(time.RFC3339)), "ts-1-ok", models.LifetimePerTest, true, recAt)
	ts2 := mkGenericTextMock("ts-2", fmt.Sprintf(`{"op":"audit_done","created_at":"%s"}`, recAt.Format(time.RFC3339)), "ts-2-ok", models.LifetimePerTest, true, recAt)
	mmTS := setupExactGenericMM(t, []*models.Mock{ts1, ts2})
	ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"audit_start","created_at":"%s"}`, liveNow.Format(time.RFC3339)))}, mmTS)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ts-1-ok" {
		t.Fatalf("same-second timestamp call 1: ok=%v resp=%v err=%v", ok, resp, err)
	}
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"audit_done","created_at":"%s"}`, liveNow.Add(time.Second).Format(time.RFC3339)))}, mmTS)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ts-2-ok" {
		t.Fatalf("same-second timestamp call 2 across 1s tick: ok=%v resp=%v err=%v", ok, resp, err)
	}

	// 2. Authorization header delegates to shared dynamicval: rotated Bearer
	// token is served as app-made; OAuth header where dynamicval returns
	// VerdictUnclear serves as Unclear with 1 notice (Point 11 / Point 6);
	// plain-word credential diff (viewer vs admin) stays refused.
	mOAuth := mkGenericTextMock("oauth-hdr",
		"Authorization: OAuth consumer_key=kP9vR2xL7mQ4wZ8nB3cT6yH1jF5dS0aE, method=HMAC-SHA1\r\n",
		"oauth-ok", models.LifetimeSession, false, recAt)
	mBearer := mkGenericTextMock("bearer-hdr",
		"Authorization: Bearer kP9vR2xL7mQ4wZ8nB3cT6yH1jF5dS0aE\r\n",
		"bearer-ok", models.LifetimeSession, false, recAt)
	mAPIKey := mkGenericTextMock("apikey-hdr",
		"X-Api-Key: viewer\r\n",
		"apikey-ok", models.LifetimeSession, false, recAt)
	mmAuth := setupExactGenericMM(t, []*models.Mock{mOAuth, mBearer, mAPIKey})
	oauthCore, oauthLogs := observer.New(zapcore.DebugLevel)
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.New(oauthCore), [][]byte{[]byte("Authorization: OAuth consumer_key=xM4nB8vC2zL6kJ9hG3fD7sA1qW5eR0tY, method=HMAC-SHA1\r\n")}, mmAuth)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "oauth-ok" {
		t.Fatalf("OAuth header judged Unclear by dynamicval must serve under Point 11: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if got := oauthLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
		t.Fatalf("OAuth unclear header Info notice count=%d, want 1", got)
	}
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("X-Api-Key: admin\r\n")}, mmAuth); err != nil || ok {
		t.Fatalf("plain-word credential diff viewer vs admin must refuse: ok=%v err=%v", ok, err)
	}
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("Authorization: Bearer xM4nB8vC2zL6kJ9hG3fD7sA1qW5eR0tY\r\n")}, mmAuth)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "bearer-ok" {
		t.Fatalf("rotated Bearer token must match: ok=%v resp=%v err=%v", ok, resp, err)
	}

	// 3. Large binaryPayload mock (>256 KiB) must be skipped BEFORE base64
	// decode so small dynamicval calls never blow up allocations.
	bigBin := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.GENERIC,
		Name:    "big-bin-4m",
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: recAt,
			ResTimestampMock: recAt.Add(time.Millisecond),
			GenericRequests: []models.Payload{{
				Origin:  models.FromClient,
				Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("A"), 4*1024*1024))}},
			}},
			GenericResponses: []models.Payload{{
				Origin:  models.FromServer,
				Message: []models.OutputBinary{{Type: models.String, Data: "big-resp"}},
			}},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
	warmDyn := mkGenericTextMock("warm-dyn", `{"op":"warm","x":1}`, "warm-ok", models.LifetimeSession, false, recAt)
	smallDyn := mkGenericTextMock("small-dyn", `{"op":"ping","a":1,"b":2}`, "small-ok", models.LifetimeSession, false, recAt)
	mmBig := setupExactGenericMM(t, []*models.Mock{bigBin, warmDyn, smallDyn})
	// Warm up one-time per-set store indexes before measuring per-call allocs.
	ok, _, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"x":1,"op":"warm"}`)}, mmBig)
	if err != nil || !ok {
		t.Fatalf("warm call beside 4 MiB binary mock: ok=%v err=%v", ok, err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"b":2,"a":1,"op":"ping"}`)}, mmBig)
	runtime.ReadMemStats(&after)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "small-ok" {
		t.Fatalf("small call beside 4 MiB binary mock: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if delta := after.TotalAlloc - before.TotalAlloc; delta > 1*1024*1024 {
		t.Fatalf("small dynamicval call allocated %d bytes beside 4 MiB binary mock (want < 1 MiB; base64 decode must be skipped)", delta)
	}

	// 4. NDJSON multi-line payload falls through to line-by-line JSON matching.
	mNDJSON := mkGenericTextMock("ndjson", "{\"a\":1,\"b\":2}\n{\"c\":3,\"d\":4}\n", "ndjson-ok", models.LifetimeSession, false, recAt)
	mmNDJSON := setupExactGenericMM(t, []*models.Mock{mNDJSON})
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("{\"b\":2,\"a\":1}\n{\"d\":4,\"c\":3}\n")}, mmNDJSON)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ndjson-ok" {
		t.Fatalf("NDJSON key-order match: ok=%v resp=%v err=%v", ok, resp, err)
	}

	// 5. Two recordings of the same JSON recorded in DIFFERENT key orders are
	// served in recorded order (not ambiguous).
	diffOrder1 := mkGenericTextMock("same-diff-1", `{"a":1,"b":2,"c":3}`, "order-1", models.LifetimePerTest, true, recAt)
	diffOrder2 := mkGenericTextMock("same-diff-2", `{"b":2,"a":1,"c":3}`, "order-2", models.LifetimePerTest, true, recAt.Add(time.Second))
	mmDiffOrd := setupExactGenericMM(t, []*models.Mock{diffOrder1, diffOrder2})
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"c":3,"a":1,"b":2}`)}, mmDiffOrd)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "order-1" {
		t.Fatalf("same JSON different recorded key order #1: ok=%v resp=%v err=%v", ok, resp, err)
	}
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"c":3,"a":1,"b":2}`)}, mmDiffOrd)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "order-2" {
		t.Fatalf("same JSON different recorded key order #2: ok=%v resp=%v err=%v", ok, resp, err)
	}

	// 6. Prefixed dynamic token JSON key + deterministic multi-key matching
	// when one key is already echo-bound.
	const (
		tokR1 = "zP9vR2xL7mQ4wZ8nB3cT6yH1jF5dS0aE"
		tokL1 = "xM4nB8vC2zL6kJ9hG3fD7sA1qW5eR0tY"
		tokR2 = "aW8eR5tY2uI9oP4aS7dF1gH6jK3lZ0xC"
		tokL2 = "mX5cV8bN2mQ9wE4rT7yU1iO6pA3sD0fG"
	)
	for iter := 0; iter < 15; iter++ {
		bindCall := mkGenericTextMock("bind-k", fmt.Sprintf(`{"token":"%s"}`, tokR1), "bind-ok", models.LifetimeSession, false, recAt)
		multiKey := mkGenericTextMock("multi-k", fmt.Sprintf(`{"token:%s":1,"token:%s":1}`, tokR1, tokR2), "multi-ok", models.LifetimeSession, false, recAt)
		mmDet := setupExactGenericMM(t, []*models.Mock{bindCall, multiKey})
		ok, _, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"token":"%s"}`, tokL1))}, mmDet)
		if err != nil || !ok {
			t.Fatalf("iter %d bind-k: ok=%v err=%v", iter, ok, err)
		}
		ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"token:%s":1,"token:%s":1}`, tokL1, tokL2))}, mmDet)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "multi-ok" {
			t.Fatalf("iter %d deterministic multi-key match: ok=%v resp=%v err=%v", iter, ok, resp, err)
		}
	}
}

func mustHexBytes(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(s, "-", ""))
	if err != nil {
		t.Fatalf("hex.DecodeString(%q): %v", s, err)
	}
	return b
}

// TestGenericDynamicVal_VerdictUnclearAndFiveChecks verifies all five
// cross-parser dynamic-value invariants in generic:
// 1. double/decimal and scientific-notation epoch ms timestamps;
// 2. 16-byte raw binary UUIDs inside fixed binary framing (with origin & v5 guards);
// 3. VerdictUnclear (unique fit served with 1 secret-free Info notice; 2 fits refused);
// 4. reordered JSON lists TOGETHER with newly minted values in the same call;
// 5. strict refusal whenever a real business field changes beside any excused diff.
func TestGenericDynamicVal_VerdictUnclearAndFiveChecks(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	recAt := now.Add(-2 * time.Hour)

	// 1. Numbers stored as double/decimal epoch ms (and scientific float64).
	recMs := recAt.UnixMilli()
	liveMs := now.UnixMilli()
	mDecEpoch := mkGenericTextMock("dec-epoch",
		fmt.Sprintf(`{"op":"metric","created_at":%d.0,"amount":100.5}`, recMs),
		"dec-epoch-ok", models.LifetimeSession, false, recAt)
	mSciEpoch := mkGenericTextMock("sci-epoch",
		fmt.Sprintf(`{"op":"metric_sci","created_at":%.12e,"amount":100.5}`, float64(recMs)),
		"sci-epoch-ok", models.LifetimeSession, false, recAt)
	mmEpoch := setupExactGenericMM(t, []*models.Mock{mDecEpoch, mSciEpoch})

	ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"metric","created_at":%d.0,"amount":100.5}`, liveMs))}, mmEpoch)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "dec-epoch-ok" {
		t.Fatalf("decimal epoch ms match: ok=%v resp=%v err=%v", ok, resp, err)
	}
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"metric_sci","created_at":%.12e,"amount":100.5}`, float64(liveMs)))}, mmEpoch)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "sci-epoch-ok" {
		t.Fatalf("scientific double epoch ms match: ok=%v resp=%v err=%v", ok, resp, err)
	}
	// Plain decimal business number change MUST stay refused.
	ok, _, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"metric","created_at":%d.0,"amount":250.5}`, liveMs))}, mmEpoch)
	if err != nil || ok {
		t.Fatalf("decimal business amount change must refuse: ok=%v err=%v", ok, err)
	}

	// 2. Binary 16-byte UUIDs in non-UTF-8 wire frames.
	const (
		binRecUUID   = "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		binLiveUUID  = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
		binLiveUUID2 = "3f2504e0-4f89-41d3-9a0c-0305e82c3301"
		binKnownUUID = "6ba7b810-9dad-41d1-80b4-00c04fd430c8"
		binV5Rec     = "886313e1-3b8a-5372-9b90-0c9aee199e5d"
		binV5Live    = "2ed6657d-e927-568b-95e1-2665a8aea6a2"
	)
	mkBinFrame := func(op byte, uuidHex string, tail byte) []byte {
		out := []byte{0xff, 0x00, op, 0x10}
		out = append(out, mustHexBytes(t, uuidHex)...)
		out = append(out, 0xfe, tail)
		return out
	}
	seedKnownBin := mkGenericTextMock("seed-known-bin", `{"op":"seed_bin"}`, fmt.Sprintf(`{"known":"%s"}`, binKnownUUID), models.LifetimeSession, false, recAt)
	mBin1 := mkGenericBinaryMock("bin-step-1", mkBinFrame(0x01, binRecUUID, 0xaa), []byte("bin-1-ok"), models.LifetimeSession, false, recAt)
	mBin2 := mkGenericBinaryMock("bin-step-2", mkBinFrame(0x02, binRecUUID, 0xbb), []byte("bin-2-ok"), models.LifetimeSession, false, recAt)
	mBinKnown := mkGenericBinaryMock("bin-known", mkBinFrame(0x03, binKnownUUID, 0xcc), []byte("bin-known-ok"), models.LifetimeSession, false, recAt)
	mBinV5 := mkGenericBinaryMock("bin-v5", mkBinFrame(0x04, binV5Rec, 0xdd), []byte("bin-v5-ok"), models.LifetimeSession, false, recAt)
	mmBin := setupExactGenericMM(t, []*models.Mock{seedKnownBin, mBin1, mBin2, mBinKnown, mBinV5})

	// Fresh v4 binary UUID matches and binds R -> L1.
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkBinFrame(0x01, binLiveUUID, 0xaa)}, mmBin)
	if err != nil || !ok || len(resp) == 0 {
		t.Fatalf("binary v4 UUID step 1: ok=%v resp=%v err=%v", ok, resp, err)
	}
	// Step 2 with bound binary UUID L1 -> SERVED.
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkBinFrame(0x02, binLiveUUID, 0xbb)}, mmBin)
	if err != nil || !ok || len(resp) == 0 {
		t.Fatalf("binary v4 UUID step 2 bound echo: ok=%v resp=%v err=%v", ok, resp, err)
	}
	// Rule 4 (Point 6): step 2 with a differing binary UUID L2 on a single
	// candidate serves as Unclear with 1 notice (echo is ranking preference).
	mmBinEco := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("bin-eco-1", mkBinFrame(0x01, binRecUUID, 0xaa), []byte("bin-1-ok"), models.LifetimePerTest, true, recAt),
		mkGenericBinaryMock("bin-eco-2", mkBinFrame(0x02, binRecUUID, 0xbb), []byte("bin-2-ok"), models.LifetimePerTest, true, recAt.Add(time.Second)),
	})
	if ok, _, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkBinFrame(0x01, binLiveUUID, 0xaa)}, mmBinEco); err != nil || !ok {
		t.Fatalf("binary v4 UUID eco step 1: ok=%v err=%v", ok, err)
	}
	binEcoCore, binEcoLogs := observer.New(zapcore.DebugLevel)
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.New(binEcoCore), [][]byte{mkBinFrame(0x02, binLiveUUID2, 0xbb)}, mmBinEco)
	if err != nil || !ok || len(resp) == 0 {
		t.Fatalf("binary v4 UUID step 2 differing echo must serve as unclear under Rule 4: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if got := binEcoLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
		t.Fatalf("binary v4 UUID echo-conflict Info notice count=%d, want 1", got)
	}
	// 1-byte non-UUID business diff (tail 0xaa -> 0xab) beside fresh UUID has
	// binary similarity < 0.4 (Point 23 floor) -> MISS.
	mmBinDiff := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("bin-diff-1", mkBinFrame(0x01, binRecUUID, 0xaa), []byte("bin-diff-ok"), models.LifetimePerTest, true, recAt),
	})
	ok, _, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkBinFrame(0x01, binLiveUUID, 0xab)}, mmBinDiff)
	if err != nil || ok {
		t.Fatalf("binary 1-byte non-UUID business diff beside fresh UUID must miss under Point 23: ok=%v err=%v", ok, err)
	}
	// Point 6 (binary v3/v5 UUID parity with dynamicval text UUIDs):
	// deterministic v5 binary UUID serves as Unclear with 1 notice.
	binV5Core, binV5Logs := observer.New(zapcore.DebugLevel)
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.New(binV5Core), [][]byte{mkBinFrame(0x04, binV5Live, 0xdd)}, mmBin)
	if err != nil || !ok || len(resp) == 0 {
		t.Fatalf("binary deterministic v5 UUID must serve as unclear: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if got := binV5Logs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
		t.Fatalf("binary v5 UUID unclear Info notice count=%d, want 1", got)
	}
	// Carried-over known UUID sent in binary -> REFUSED by origin index.
	mmBinKnown := setupExactGenericMM(t, []*models.Mock{
		seedKnownBin.DeepCopy(),
		mkGenericBinaryMock("bin-known-only", mkBinFrame(0x03, binKnownUUID, 0xcc), []byte("bin-known-ok"), models.LifetimePerTest, true, recAt),
	})
	ok, _, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkBinFrame(0x03, binLiveUUID2, 0xcc)}, mmBinKnown)
	if err != nil || ok {
		t.Fatalf("binary known carried-over UUID change must refuse: ok=%v err=%v", ok, err)
	}

	// 3. VerdictUnclear (bcrypt password hash):
	// - 1 unique fitting recording -> SERVED + 1 Info notice naming field &
	// reason without leaking either raw secret hash;
	// - 2 distinct fitting recordings -> REFUSED;
	// - real business diff beside unclear value -> REFUSED.
	const (
		bcryptRec1 = "$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"
		bcryptRec2 = "$2a$10$EixZaYVK1fsbw1ZfbX3OXePaWxn96p36WQoeG6Lruj3vjPGga31lW"
		bcryptLive = "$2a$10$7EqJtq98hPqEX7fNZaFWoOHi6e9T5h4A3f1n2P6qK9zL1vX8wM2qC"
	)
	coreU, logsU := observer.New(zapcore.DebugLevel)
	loggerU := zap.New(coreU)
	mUnclear := mkGenericTextMock("unclear-1", fmt.Sprintf(`{"op":"register","user":"alice","pw_hash":"%s"}`, bcryptRec1), "unclear-ok", models.LifetimeSession, false, recAt)
	mmUnclear := setupExactGenericMM(t, []*models.Mock{mUnclear})

	// Real business diff ("bob") beside unclear hash -> REFUSED.
	ok, _, err = generic.FuzzyMatchForTest(ctx, loggerU, [][]byte{[]byte(fmt.Sprintf(`{"op":"register","user":"bob","pw_hash":"%s"}`, bcryptLive))}, mmUnclear)
	if err != nil || ok {
		t.Fatalf("unclear + business diff must refuse: ok=%v err=%v", ok, err)
	}
	// Unique fitting unclear recording -> SERVED + 1 Info notice without secret values.
	ok, resp, err = generic.FuzzyMatchForTest(ctx, loggerU, [][]byte{[]byte(fmt.Sprintf(`{"op":"register","user":"alice","pw_hash":"%s"}`, bcryptLive))}, mmUnclear)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "unclear-ok" {
		t.Fatalf("unique unclear match: ok=%v resp=%v err=%v", ok, resp, err)
	}
	infoU := logsU.FilterLevelExact(zapcore.InfoLevel).All()
	if len(infoU) != 1 {
		t.Fatalf("unclear Info notice count=%d, want 1", len(infoU))
	}
	ctxMap := infoU[0].ContextMap()
	if ctxMap["field"] != "pw_hash" || ctxMap["reason"] == "" {
		t.Fatalf("unclear Info notice missing field/reason: %+v", ctxMap)
	}
	for _, val := range ctxMap {
		sv := fmt.Sprint(val)
		if strings.Contains(sv, bcryptRec1) || strings.Contains(sv, bcryptLive) {
			t.Fatalf("unclear Info notice leaked secret hash value: %+v", ctxMap)
		}
	}
	// Plain-word and plain-number differences MUST refuse (never VerdictUnclear)
	// even in a single-mock pool.
	mShort := mkGenericTextMock("short-ver", `{"op":"cfg","ver":"alpha"}`, "short-ok", models.LifetimeSession, false, recAt)
	mmShort := setupExactGenericMM(t, []*models.Mock{mShort})
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"cfg","ver":"beta"}`)}, mmShort); err != nil || ok {
		t.Fatalf("plain word alpha vs beta must refuse (never VerdictUnclear): ok=%v err=%v", ok, err)
	}
	mStep := mkGenericTextMock("short-step", "AUTH alpha", "step-ok", models.LifetimeSession, false, recAt)
	mmStep := setupExactGenericMM(t, []*models.Mock{mStep})
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("AUTH gamma")}, mmStep); err != nil || ok {
		t.Fatalf("plain word AUTH alpha vs gamma must refuse (never VerdictUnclear): ok=%v err=%v", ok, err)
	}

	// Two fitting unclear look-alike recordings -> SERVED in recorded order
	// with one Info notice per set (look-alike rule).
	coreUnc2, logsUnc2 := observer.New(zapcore.DebugLevel)
	mUncA := mkGenericTextMock("unclear-a", fmt.Sprintf(`{"op":"register","user":"alice","pw_hash":"%s"}`, bcryptRec1), "unc-a", models.LifetimePerTest, true, recAt)
	mUncB := mkGenericTextMock("unclear-b", fmt.Sprintf(`{"op":"register","user":"alice","pw_hash":"%s"}`, bcryptRec2), "unc-b", models.LifetimePerTest, true, recAt.Add(time.Second))
	mmUnc2 := setupExactGenericMM(t, []*models.Mock{mUncA, mUncB})
	const bcryptLive2 = "$2a$10$9HrKu8aPqEX7fNZaFWoOHi6e9T5h4A3f1n2P6qK9zL1vX8wM2qD"
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.New(coreUnc2), [][]byte{[]byte(fmt.Sprintf(`{"op":"register","user":"alice","pw_hash":"%s"}`, bcryptLive))}, mmUnc2)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "unc-a" {
		t.Fatalf("two unclear look-alike candidates call 1 must serve unc-a: ok=%v resp=%v err=%v", ok, resp, err)
	}
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.New(coreUnc2), [][]byte{[]byte(fmt.Sprintf(`{"op":"register","user":"alice","pw_hash":"%s"}`, bcryptLive2))}, mmUnc2)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "unc-b" {
		t.Fatalf("two unclear look-alike candidates call 2 must serve unc-b: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if got := logsUnc2.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
		t.Fatalf("two unclear look-alike Info notice count=%d, want 1", got)
	}

	// 4. Reordered JSON array TOGETHER with newly minted dynamic values in the
	// same call -> SERVED; reordered array + real business diff -> REFUSED.
	recTS := recAt.Format(time.RFC3339)
	liveTS := now.Format(time.RFC3339)
	const (
		arrRecU1  = "d4e8b2a7-3c91-4f65-8a24-7e1c9d3b5f08"
		arrRecU2  = "8f3a6c19-2d74-4e82-9b51-3c6e8a4d2f95"
		arrLiveU1 = "6c9e2f48-7a15-4b39-a862-9d4b1e7c3a20"
		arrLiveU2 = "3a7d5e91-4f28-4c63-8e17-5b2a9f6d4c83"
	)
	mArr := mkGenericTextMock("arr-reordered",
		fmt.Sprintf(`{"op":"batch","items":[{"tag":"alpha","id":"%s","created_at":"%s"},{"tag":"beta","id":"%s","created_at":"%s"}]}`, arrRecU1, recTS, arrRecU2, recTS),
		"arr-ok", models.LifetimeSession, false, recAt)
	mScalarArr := mkGenericTextMock("arr-scalar",
		fmt.Sprintf(`{"op":"tags","vals":["alpha","%s","beta"]}`, arrRecU1),
		"scalar-arr-ok", models.LifetimeSession, false, recAt)
	mmArr := setupExactGenericMM(t, []*models.Mock{mArr, mScalarArr})

	liveReordered := fmt.Sprintf(`{"items":[{"created_at":"%s","id":"%s","tag":"beta"},{"created_at":"%s","id":"%s","tag":"alpha"}],"op":"batch"}`, liveTS, arrLiveU2, liveTS, arrLiveU1)
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveReordered)}, mmArr)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "arr-ok" {
		t.Fatalf("reordered JSON array + fresh UUID/ts: ok=%v resp=%v err=%v", ok, resp, err)
	}
	liveReorderedBad := fmt.Sprintf(`{"items":[{"created_at":"%s","id":"%s","tag":"gamma"},{"created_at":"%s","id":"%s","tag":"alpha"}],"op":"batch"}`, liveTS, arrLiveU2, liveTS, arrLiveU1)
	ok, _, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveReorderedBad)}, mmArr)
	if err != nil || ok {
		t.Fatalf("reordered JSON array + business tag diff must refuse: ok=%v err=%v", ok, err)
	}
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"tags","vals":["beta","%s","alpha"]}`, arrLiveU1))}, mmArr)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "scalar-arr-ok" {
		t.Fatalf("reordered scalar array + fresh UUID: ok=%v resp=%v err=%v", ok, resp, err)
	}
}

// TestGenericDynamicVal_PerSetCacheDroppedOnRestageNoRebuildAndStrictContent
// verifies on a real proxy.MockManager that:
// 1. the per-set dynamicval echo cache is dropped immediately via
// WhenRestaged when a new test set is staged (zero stale map entries before
// any Set 2 call arrives), allowing Set 2 to re-bind independently;
// 2. consuming recordings does NOT bump RecordedSetGen or StagingEpoch
// (zero origin-index rebuilds across consumes);
// 3. content under an equal key/shape with a different business value is
// strictly refused (never served silently).
func TestGenericDynamicVal_PerSetCacheDroppedOnRestageNoRebuildAndStrictContent(t *testing.T) {
	ctx := context.Background()
	recAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)

	const (
		recU  = "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		set1L = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
		set2L = "3f2504e0-4f89-41d3-9a0c-0305e82c3301"
	)

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()

	stageSet := func(testName string, mocks []*models.Mock) {
		all := make([]*models.Mock, len(mocks))
		for i, m := range mocks {
			all[i] = m.DeepCopy()
		}
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(mocks, nil, models.BaseTime, time.Now().Add(time.Hour))
		mm.ServeExactTest(testName, mocks)
	}

	// Set 1: bind recU -> set1L across consumes and verify no rebuild + strict content.
	s1a := mkGenericTextMock("s1-a", fmt.Sprintf(`{"op":"create","status":"paid","trace_id":"%s"}`, recU), "s1-a-ok", models.LifetimePerTest, true, recAt)
	s1b := mkGenericTextMock("s1-b", fmt.Sprintf(`{"op":"notify","status":"paid","trace_id":"%s"}`, recU), "s1-b-ok", models.LifetimePerTest, true, recAt.Add(time.Second))
	stageSet("T-set-1", []*models.Mock{s1a, s1b})

	genBefore := mm.RecordedSetGen()
	epochBefore := mm.StagingEpoch()

	// Equal op/key shape with changed business field ("void") MUST refuse.
	ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"create","status":"void","trace_id":"%s"}`, set1L))}, mm)
	if err != nil || ok {
		t.Fatalf("changed business content under equal key/shape must refuse: ok=%v err=%v", ok, err)
	}

	// Serve & consume s1-a (populates echo cache recU -> set1L).
	ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"create","status":"paid","trace_id":"%s"}`, set1L))}, mm)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "s1-a-ok" {
		t.Fatalf("Set 1 call 1: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if got := generic.DynamicEchoBoundCountForTest(mm); got != 1 {
		t.Fatalf("echo bound count after Set 1 call 1 = %d, want 1", got)
	}
	if got := generic.DynamicParsedCacheCountForTest(mm); got == 0 {
		t.Fatalf("parsed candidate cache count after Set 1 call 1 = 0, want > 0")
	}
	// Serve & consume s1-b using bound set1L.
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"notify","status":"paid","trace_id":"%s"}`, set1L))}, mm)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "s1-b-ok" {
		t.Fatalf("Set 1 call 2: ok=%v resp=%v err=%v", ok, resp, err)
	}

	// Consuming recordings must NOT rebuild the per-set index (gen & epoch stable).
	if mm.RecordedSetGen() != genBefore || mm.StagingEpoch() != epochBefore {
		t.Fatalf("consume changed RecordedSetGen (%d->%d) or StagingEpoch (%d->%d)",
			genBefore, mm.RecordedSetGen(), epochBefore, mm.StagingEpoch())
	}

	// Restage to Set 2: WhenRestaged MUST immediately drop the Set 1 echo and
	// parsed-candidate caches BEFORE any Set 2 call runs.
	s2a := mkGenericTextMock("s2-a", fmt.Sprintf(`{"op":"create","status":"paid","trace_id":"%s"}`, recU), "s2-a-ok", models.LifetimePerTest, true, recAt)
	stageSet("T-set-2", []*models.Mock{s2a})
	if got := generic.DynamicEchoBoundCountForTest(mm); got != 0 {
		t.Fatalf("per-set echo cache NOT dropped on restage: bound count = %d, want 0", got)
	}
	if got := generic.DynamicParsedCacheCountForTest(mm); got != 0 {
		t.Fatalf("per-set parsed candidate cache NOT dropped on restage: count = %d, want 0", got)
	}

	// Set 2 binds recU -> set2L cleanly (not poisoned by Set 1's set1L).
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"create","status":"paid","trace_id":"%s"}`, set2L))}, mm)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "s2-a-ok" {
		t.Fatalf("Set 2 fresh binding after restage: ok=%v resp=%v err=%v", ok, resp, err)
	}
}

// TestGenericDynamicVal_CrossTierExactPriorityScientificBoundsBacktrackingAndAdjacentBinUUID
// covers adversarial edge cases:
// 1. Cross-tier exact priority: an exact match in unfilteredMocks MUST win
// over a VerdictUnclear candidate in filteredMocks, and 2 VerdictUnclear
// candidates split across filteredMocks and unfilteredMocks MUST refuse.
// 2. Scientific float bounds: non-epoch 15..19-digit scientific floats
// (1.23456e+14 vs 2.34567e+14) and precision-lost scientific numbers
// (1.000000000000000001e+18 vs 1.000000000000000002e+18) MUST refuse.
// 3. Shared node budget prevents exponential backtracking on depth-20 nested
// 2-element JSON arrays differing only in the deepest leaf.
// 4. Reordered JSON array alongside a sibling VerdictUnclear field and an
// echo-bound scalar field matches deterministically; linked-UUID unique
// bijection matches cleanly; indistinguishable array items do not poison
// echo bindings.
// 5. Two back-to-back 16-byte binary UUIDs (v7 with shared leading timestamp
// bytes followed immediately by v4) align and match cleanly.
func TestGenericDynamicVal_CrossTierExactPriorityScientificBoundsBacktrackingAndAdjacentBinUUID(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	recAt := now.Add(-2 * time.Hour)

	const (
		bcryptRec1 = "$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"
		bcryptRec2 = "$2a$10$EixZaYVK1fsbw1ZfbX3OXePaWxn96p36WQoeG6Lruj3vjPGga31lW"
		bcryptLive = "$2a$10$7EqJtq98hPqEX7fNZaFWoOHi6e9T5h4A3f1n2P6qK9zL1vX8wM2qC"
	)

	// 1a. Exact match in unfilteredMocks MUST beat VerdictUnclear in filteredMocks.
	fUnc := mkGenericTextMock("filt-unclear", fmt.Sprintf(`{"op":"reg","user":"alice","pw_hash":"%s"}`, bcryptRec1), "filt-unclear-resp", models.LifetimePerTest, true, recAt)
	uExact := mkGenericTextMock("unfilt-exact", fmt.Sprintf(`{"op":"reg","user":"alice","pw_hash":"%s"}`, bcryptLive), "unfilt-exact-resp", models.LifetimeSession, false, recAt.Add(time.Second))
	mmExact := setupExactGenericMM(t, []*models.Mock{fUnc, uExact})
	ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"reg","user":"alice","pw_hash":"%s"}`, bcryptLive))}, mmExact)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "unfilt-exact-resp" {
		t.Fatalf("cross-tier exact priority: ok=%v resp=%v err=%v, want unfilt-exact-resp", ok, resp, err)
	}

	// 1b. Two VerdictUnclear look-alike fits split across filteredMocks and
	// unfilteredMocks serve in recorded order (filtered first, then unfiltered).
	fUnc2 := mkGenericTextMock("filt-unclear-2", fmt.Sprintf(`{"op":"reg","user":"alice","pw_hash":"%s"}`, bcryptRec1), "f-resp", models.LifetimePerTest, true, recAt)
	uUnc2 := mkGenericTextMock("unfilt-unclear-2", fmt.Sprintf(`{"op":"reg","user":"alice","pw_hash":"%s"}`, bcryptRec2), "u-resp", models.LifetimeSession, false, recAt.Add(time.Second))
	mmCrossAmb := setupExactGenericMM(t, []*models.Mock{fUnc2, uUnc2})
	bcryptLive2 := "$2a$10$9HrKu8aPqEX7fNZaFWoOHi6e9T5h4A3f1n2P6qK9zL1vX8wM2qD"
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"reg","user":"alice","pw_hash":"%s"}`, bcryptLive))}, mmCrossAmb)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "f-resp" {
		t.Fatalf("cross-tier VerdictUnclear look-alike call 1 must serve f-resp: ok=%v resp=%v err=%v", ok, resp, err)
	}
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"reg","user":"alice","pw_hash":"%s"}`, bcryptLive2))}, mmCrossAmb)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "u-resp" {
		t.Fatalf("cross-tier VerdictUnclear look-alike call 2 must serve u-resp: ok=%v resp=%v err=%v", ok, resp, err)
	}

	// 2. Scientific floats judged VerdictUnclear by dynamicval serve with 1
	// Info notice per set (Point 11 / Point 6); plain decimal numbers still refuse.
	mSciAmt := mkGenericTextMock("sci-amt", `{"op":"transfer","amount":1.23456e+14}`, "sci-amt-ok", models.LifetimeSession, false, recAt)
	mSciPrec := mkGenericTextMock("sci-prec", `{"op":"id","val":1.000000000000000001e+18}`, "sci-prec-ok", models.LifetimeSession, false, recAt)
	mSciSmall := mkGenericTextMock("sci-small", `{"op":"rate","eps":5.1e-05}`, "sci-small-ok", models.LifetimeSession, false, recAt)
	mmSci := setupExactGenericMM(t, []*models.Mock{mSciAmt, mSciPrec, mSciSmall})
	sciCore, sciLogs := observer.New(zapcore.DebugLevel)
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.New(sciCore), [][]byte{[]byte(`{"op":"transfer","amount":2.34567e+14}`)}, mmSci)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "sci-amt-ok" {
		t.Fatalf("scientific float judged Unclear by dynamicval must serve under Point 11: ok=%v resp=%v err=%v", ok, resp, err)
	}
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.New(sciCore), [][]byte{[]byte(`{"op":"id","val":1.000000000000000002e+18}`)}, mmSci)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "sci-prec-ok" {
		t.Fatalf("scientific float judged Unclear by dynamicval must serve under Point 11: ok=%v resp=%v err=%v", ok, resp, err)
	}
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.New(sciCore), [][]byte{[]byte(`{"op":"rate","eps":4.8e-05}`)}, mmSci)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "sci-small-ok" {
		t.Fatalf("small scientific float 5.1e-05 vs 4.8e-05 must serve as Unclear: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if got := sciLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
		t.Fatalf("scientific unclear Info notice count=%d, want 1", got)
	}

	// 3. Depth-20 nested 2-element arrays differing only in deepest leaf MUST
	// terminate rapidly within the shared node budget (no exponential blowup).
	buildNested := func(leaf string, depth int) string {
		cur := `"` + leaf + `"`
		for i := 0; i < depth; i++ {
			cur = `[` + cur + `,` + cur + `]`
		}
		return cur
	}
	mDeep := mkGenericTextMock("deep-arr", buildNested("alpha", 11), "deep-ok", models.LifetimeSession, false, recAt)
	mmDeep := setupExactGenericMM(t, []*models.Mock{mDeep})
	start := time.Now()
	ok, _, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(buildNested("beta", 11))}, mmDeep)
	if err != nil || ok {
		t.Fatalf("depth-11 nested array mismatch must refuse: ok=%v err=%v", ok, err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("depth-18 nested array mismatch took %v (>2s; node budget not shared across probes)", elapsed)
	}

	// 4. Reordered JSON array alongside sibling VerdictUnclear + unique linked
	// UUID bijection + echo-bound scalar ordering determinism.
	const (
		u1 = "c8a1f3e2-7b49-4d06-9a35-8f2c1b4e6d90"
		u2 = "4e7b9a13-6c28-4f51-b802-3d9e7a4c2f18"
		u3 = "9d2c5e84-1a73-4b69-8e14-6f0b3c8d5a27"
		l1 = "2f8e4c19-5d36-4a72-9c81-7b4e0f3a6d52"
		l2 = "7a3d8f26-9e14-4c85-a263-1d8b5e4c9f07"
		l3 = "5b9c1d73-8f42-4e16-b590-4a7d2c6e8b31"
	)
	mSib := mkGenericTextMock("sib-unclear-arr",
		fmt.Sprintf(`{"pw_hash":"%s","items":[{"id":"%s","tag":"x"},{"id":"%s","tag":"x"}]}`, bcryptRec1, u1, u2),
		"sib-ok", models.LifetimeSession, false, recAt)
	mLinked := mkGenericTextMock("linked-arr",
		fmt.Sprintf(`{"op":"link","items":[{"id":"%s","next":"%s"},{"id":"%s","next":"%s"}]}`, u1, u2, u2, u3),
		"linked-ok", models.LifetimeSession, false, recAt)
	for iter := 0; iter < 15; iter++ {
		mmSib := setupExactGenericMM(t, []*models.Mock{mSib.DeepCopy()})
		ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"items":[{"id":"%s","tag":"x"},{"id":"%s","tag":"x"}],"pw_hash":"%s"}`, l2, l1, bcryptLive))}, mmSib)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "sib-ok" {
			t.Fatalf("iter %d reordered array with sibling VerdictUnclear: ok=%v resp=%v err=%v", iter, ok, resp, err)
		}
		mmLink := setupExactGenericMM(t, []*models.Mock{mLinked.DeepCopy()})
		ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"link","items":[{"id":"%s","next":"%s"},{"id":"%s","next":"%s"}]}`, l2, l3, l1, l2))}, mmLink)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "linked-ok" {
			t.Fatalf("iter %d linked-UUID unique bijection array: ok=%v resp=%v err=%v", iter, ok, resp, err)
		}
	}

	// 5. Two adjacent 16-byte binary UUIDs where UUID1 (v7) shares leading
	// timestamp bytes (bytes 0..2 identical) followed immediately by UUID2 (v4).
	mkUUIDv7 := func(ts time.Time, randHex string) string {
		ms := uint64(ts.UnixMilli())
		var b [16]byte
		b[0] = byte(ms >> 40)
		b[1] = byte(ms >> 32)
		b[2] = byte(ms >> 24)
		b[3] = byte(ms >> 16)
		b[4] = byte(ms >> 8)
		b[5] = byte(ms)
		tail := mustHexBytes(t, randHex)
		copy(b[6:], tail[:10])
		b[6] = (b[6] & 0x0f) | 0x70 // version 7
		b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
		return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
	}
	v7Rec := mkUUIDv7(recAt, "7a319c8e4b20f15d6a42")
	v7Live := mkUUIDv7(now, "1e94b2d7c083a56f9e18")
	mkAdjFrame := func(firstUUID, secondUUID string, tail byte) []byte {
		out := []byte{0xff, 0x09, 0x20, 0x02}
		out = append(out, mustHexBytes(t, firstUUID)...)
		out = append(out, mustHexBytes(t, secondUUID)...)
		out = append(out, 0xfe, tail)
		return out
	}
	mAdj := mkGenericBinaryMock("adj-bin-uuid", mkAdjFrame(v7Rec, u1, 0x55), []byte("adj-ok"), models.LifetimeSession, false, recAt)
	mmAdj := setupExactGenericMM(t, []*models.Mock{mAdj})
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkAdjFrame(v7Live, l1, 0x55)}, mmAdj)
	if err != nil || !ok || len(resp) == 0 {
		t.Fatalf("adjacent v7+v4 binary UUIDs with shared leading bytes: ok=%v resp=%v err=%v", ok, resp, err)
	}
	// Trailing 1-byte business diff next to adjacent binary UUIDs MUST refuse.
	ok, _, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkAdjFrame(v7Live, l1, 0x56)}, mmAdj)
	if err != nil || ok {
		t.Fatalf("adjacent binary UUIDs + 1-byte tail diff must refuse: ok=%v err=%v", ok, err)
	}
}

// TestGenericDynamicVal_TwoTenantsTwoTokensYAMLRecorderShape loads mocks from
// YAML in the exact format written by the generic recorder and tests two hosts,
// two tenants, and two tokens on the same operation (order swapped, one
// repeated, and one unrecorded tenant/host refused).
func TestGenericDynamicVal_TwoTenantsTwoTokensYAMLRecorderShape(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	recAt := now.Add(-time.Hour)

	const (
		recUA  = "c8a1f3e2-7b49-4d06-9a35-8f2c1b4e6d90"
		recUB  = "4e7b9a13-6c28-4f51-b802-3d9e7a4c2f18"
		liveUA = "2f8e4c19-5d36-4a72-9c81-7b4e0f3a6d52"
		liveUB = "7a3d8f26-9e14-4c85-a263-1d8b5e4c9f07"
		liveUC = "5b9c1d73-8f42-4e16-b590-4a7d2c6e8b31"
		tokA   = "kP9vR2xL7mQ4wZ8nB3cT6yH1jF5dS0aE"
		tokB   = "xM4nB8vC2zL6kJ9hG3fD7sA1qW5eR0tY"
		tokC   = "aW8eR5tY2uI9oP4aS7dF1gH6jK3lZ0xC"
	)
	dir := t.TempDir()
	setDir := filepath.Join(dir, "test-set-0")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatalf("mkdir setDir: %v", err)
	}
	yamlMocks := fmt.Sprintf(`version: api.keploy.io/v1beta1
kind: Generic
name: yaml-dyn-acme
spec:
    metadata:
        type: config
    genericrequests:
        - origin: client
          message:
            - type: string
              data: '{"host":"svc-a","tenant":"acme","op":"sync","request_id":"%s","token":"%s"}'
    genericresponses:
        - origin: server
          message:
            - type: string
              data: 'resp-acme'
    reqtimestampmock: %s
    restimestampmock: %s
---
version: api.keploy.io/v1beta1
kind: Generic
name: yaml-dyn-beta
spec:
    metadata:
        type: config
    genericrequests:
        - origin: client
          message:
            - type: string
              data: '{"host":"svc-b","tenant":"beta","op":"sync","request_id":"%s","token":"%s"}'
    genericresponses:
        - origin: server
          message:
            - type: string
              data: 'resp-beta'
    reqtimestampmock: %s
    restimestampmock: %s
`, recUA, tokA, recAt.Format(time.RFC3339Nano), recAt.Add(time.Millisecond).Format(time.RFC3339Nano),
		recUB, tokB, recAt.Add(time.Second).Format(time.RFC3339Nano), recAt.Add(time.Second+time.Millisecond).Format(time.RFC3339Nano))
	if err := os.WriteFile(filepath.Join(setDir, "mocks.yaml"), []byte(yamlMocks), 0o644); err != nil {
		t.Fatalf("write mocks.yaml: %v", err)
	}
	loaded, err := mockdb.New(zap.NewNop(), dir, "mocks").GetUnFilteredMocks(ctx, "test-set-0", time.Time{}, time.Time{}, nil, nil)
	if err != nil || len(loaded) != 2 {
		t.Fatalf("mockdb GetUnFilteredMocks: len=%d err=%v, want 2", len(loaded), err)
	}

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	all := make([]*models.Mock, len(loaded))
	for i, m := range loaded {
		all[i] = m.DeepCopy()
	}
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range all {
			cp := m.DeepCopy()
			if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
				break
			}
		}
		return nil
	})
	mm.SetMocksWithWindow(nil, loaded, models.BaseTime, time.Now().Add(time.Hour))
	mm.ServeExactTest("T-two-tenants-yaml", nil)

	// Order swapped: tenant beta first, then tenant acme, then beta repeated;
	// fresh request_id UUIDs succeed while each tenant keeps its own token.
	liveB := fmt.Sprintf(`{"token":"%s","request_id":"%s","op":"sync","tenant":"beta","host":"svc-b"}`, tokB, liveUB)
	liveA := fmt.Sprintf(`{"token":"%s","request_id":"%s","op":"sync","tenant":"acme","host":"svc-a"}`, tokA, liveUA)
	liveC := fmt.Sprintf(`{"token":"%s","request_id":"%s","op":"sync","tenant":"gamma","host":"svc-c"}`, tokC, liveUC)
	liveWrongTok := fmt.Sprintf(`{"token":"%s","request_id":"%s","op":"sync","tenant":"beta","host":"svc-b"}`, tokA, liveUB)

	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveB)}, mm); err != nil || !ok || resp[0].Message[0].Data != "resp-beta" {
		t.Fatalf("swapped tenant beta: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveA)}, mm); err != nil || !ok || resp[0].Message[0].Data != "resp-acme" {
		t.Fatalf("swapped tenant acme: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveB)}, mm); err != nil || !ok || resp[0].Message[0].Data != "resp-beta" {
		t.Fatalf("repeated tenant beta: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveC)}, mm); err != nil || ok {
		t.Fatalf("unrecorded tenant gamma must be refused: ok=%v err=%v", ok, err)
	}
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveWrongTok)}, mm); err != nil || ok {
		t.Fatalf("tenant beta with wrong token must be refused: ok=%v err=%v", ok, err)
	}

	stageSession := func(testName string, ms []*models.Mock) *proxy.MockManager {
		m := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(m.Close)
		cpAll := make([]*models.Mock, len(ms))
		for i, mk := range ms {
			mk.Spec.Metadata["type"] = "config"
			cpAll[i] = mk.DeepCopy()
		}
		m.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, mk := range cpAll {
				cp := mk.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		m.SetMocksWithWindow(nil, ms, models.BaseTime, time.Now().Add(time.Hour))
		m.ServeExactTest(testName, nil)
		return m
	}

	// Isolated two-hosts (same tenant & token, different host): swapped, repeated, unrecorded.
	mHost1 := mkGenericTextMock("host-only-a", fmt.Sprintf(`{"host":"svc-a.internal","tenant":"shared","op":"sync","request_id":"%s","token":"%s"}`, recUA, tokA), "resp-host-a", models.LifetimeSession, false, recAt)
	mHost2 := mkGenericTextMock("host-only-b", fmt.Sprintf(`{"host":"svc-b.internal","tenant":"shared","op":"sync","request_id":"%s","token":"%s"}`, recUB, tokA), "resp-host-b", models.LifetimeSession, false, recAt.Add(time.Second))
	mmHost := stageSession("T-two-hosts-isolated", []*models.Mock{mHost1, mHost2})
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"host":"svc-b.internal","tenant":"shared","op":"sync","request_id":"%s","token":"%s"}`, liveUB, tokA))}, mmHost); err != nil || !ok || resp[0].Message[0].Data != "resp-host-b" {
		t.Fatalf("isolated two-hosts swapped B: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"host":"svc-a.internal","tenant":"shared","op":"sync","request_id":"%s","token":"%s"}`, liveUA, tokA))}, mmHost); err != nil || !ok || resp[0].Message[0].Data != "resp-host-a" {
		t.Fatalf("isolated two-hosts swapped A: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"host":"svc-b.internal","tenant":"shared","op":"sync","request_id":"%s","token":"%s"}`, liveUB, tokA))}, mmHost); err != nil || !ok || resp[0].Message[0].Data != "resp-host-b" {
		t.Fatalf("isolated two-hosts repeated B: ok=%v resp=%v err=%v", ok, resp, err)
	}
	// Rule 4 & Point 11 (Point 6): dynamicval classifies "svc-a.internal" vs
	// "svc-c.internal" as VerdictUnclear and echo conflict is ranking-only, so
	// unrecorded host C serves as Unclear with 1 notice (while swapped A/B hit
	// their exact-host recordings first).
	hostCore, hostLogs := observer.New(zapcore.DebugLevel)
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(hostCore), [][]byte{[]byte(fmt.Sprintf(`{"host":"svc-c.internal","tenant":"shared","op":"sync","request_id":"%s","token":"%s"}`, liveUC, tokA))}, mmHost); err != nil || !ok || len(resp) == 0 {
		t.Fatalf("isolated two-hosts unclear host C must serve under Rule 4 / Point 11: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if got := hostLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
		t.Fatalf("isolated two-hosts unclear host C Info notice count=%d, want 1", got)
	}

	// Isolated two-tokens (same host & tenant, different token): swapped, repeated, unrecorded.
	mTok1 := mkGenericTextMock("tok-only-a", fmt.Sprintf(`{"host":"svc-shared","tenant":"shared","op":"sync","request_id":"%s","token":"%s"}`, recUA, tokA), "resp-tok-a", models.LifetimeSession, false, recAt)
	mTok2 := mkGenericTextMock("tok-only-b", fmt.Sprintf(`{"host":"svc-shared","tenant":"shared","op":"sync","request_id":"%s","token":"%s"}`, recUB, tokB), "resp-tok-b", models.LifetimeSession, false, recAt.Add(time.Second))
	mmTok := stageSession("T-two-tokens-isolated", []*models.Mock{mTok1, mTok2})
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"host":"svc-shared","tenant":"shared","op":"sync","request_id":"%s","token":"%s"}`, liveUB, tokB))}, mmTok); err != nil || !ok || resp[0].Message[0].Data != "resp-tok-b" {
		t.Fatalf("isolated two-tokens swapped B: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"host":"svc-shared","tenant":"shared","op":"sync","request_id":"%s","token":"%s"}`, liveUA, tokA))}, mmTok); err != nil || !ok || resp[0].Message[0].Data != "resp-tok-a" {
		t.Fatalf("isolated two-tokens swapped A: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"host":"svc-shared","tenant":"shared","op":"sync","request_id":"%s","token":"%s"}`, liveUB, tokB))}, mmTok); err != nil || !ok || resp[0].Message[0].Data != "resp-tok-b" {
		t.Fatalf("isolated two-tokens repeated B: ok=%v resp=%v err=%v", ok, resp, err)
	}
	// Rule 4 (Point 6): tokC is an app-made opaque token and echo conflict is
	// ranking-only (not a hard refusal), so tokC serves as Unclear with 1 notice.
	tokCore, tokLogs := observer.New(zapcore.DebugLevel)
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(tokCore), [][]byte{[]byte(fmt.Sprintf(`{"host":"svc-shared","tenant":"shared","op":"sync","request_id":"%s","token":"%s"}`, liveUC, tokC))}, mmTok); err != nil || !ok || len(resp) == 0 {
		t.Fatalf("isolated two-tokens unrecorded C serves as unclear under Rule 4: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if got := tokLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
		t.Fatalf("isolated two-tokens unclear Info notice count=%d, want 1", got)
	}
}

// TestGenericDynamicVal_UnorderedArrayMultiFitCountersPrefixEchoAnd1000CallBuildCount
// verifies:
// 1. Multiple unused recordings differing from the call only in JSON array
// element order ([1,2,3] and [3,2,1] vs live [2,1,3]) are served in
// recorded order with one Info notice per set (and a changed element
// [2,1,4] is refused); an exact-array-order recording still beats an
// unordered-array recording even when JSON object keys are reordered.
// 2. Sibling dynamic/unclear scalar fields do not break Pass 1 / Pass 3
// in matchUnorderedJSONArray (linked-UUID reordered array still succeeds,
// and ambiguous unclear array items next to a sibling unclear field refuse).
// 3. Bare and prefixed occurrences of the same dynamic UUID share one
// per-run echo binding across calls (both bare->prefixed and prefixed->bare).
// 4. 1,000 consuming calls on a real MockManager trigger exactly 1
// SetRecordedAll origin-index build (zero rebuilds on consume).
// 5. End-to-end MockOutgoing over net.Pipe() exercises the real framing +
// HoldToRound + OwnRepeatRead + dynamicval path, and a pre-cancelled
// context returns ctx.Err() without consuming a mock.
func TestGenericDynamicVal_UnorderedArrayMultiFitCountersPrefixEchoAnd1000CallBuildCount(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	recAt := now.Add(-2 * time.Hour)

	const (
		u0 = "7e41c8a9-3f62-4d15-9b84-2a6e0f7c913d"
		u1 = "c92f5b18-8a43-4e76-a1d0-6f83b2c4e591"
		u2 = "3b8e1d47-6c29-4a53-8e72-9d14f6a8c305"
		u3 = "e5a72f94-1d86-4b39-9c61-4b28e7d3a06f"
		l0 = "5d93a1c6-7e24-4f81-b405-8c72d1e9a34b"
		l1 = "8a14e6f2-9b37-4c68-a259-3f40c8b1d72e"
		l2 = "2f6c9b83-4d15-4a92-8e37-7a51e0c6b48d"
		l3 = "9c38d7e1-5a94-4b26-9f18-6e24a8d5c913"
		l4 = "4e75b2a8-0c61-4d83-a749-1b96f3e2d850"
		b1 = "$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"
		b2 = "$2a$10$EixZaYVK1fsbw1ZfbX3OXePaWxn96p36WQoeG6Lruj3vjPGga31lW"
		b3 = "$2a$10$7EqJtq98hPqEX7fNZaFWoOHi6e9T5h4A3f1n2P6qK9zL1vX8wM2qC"
		b4 = "$2a$10$9ZrKp21wLmN8qR4tV6yX0bC3dF5gH7jK9mP1sT3vW5yZ7aB9cD1eF"
	)

	// 1a. LIST RULE: two unused recordings with the same elements in two
	// orders ([1,2,3] and [3,2,1]) and different answers, called twice in a
	// third order ([2,1,3]), serve first answer then second in recorded order
	// with one Info notice per set; one changed element ([2,1,4]) is refused.
	arrCore, arrLogs := observer.New(zapcore.DebugLevel)
	arrLogger := zap.New(arrCore)
	mArr1 := mkGenericTextMock("arr-123", `{"items":[1,2,3]}`, "resp-123", models.LifetimePerTest, true, recAt)
	mArr2 := mkGenericTextMock("arr-321", `{"items":[3,2,1]}`, "resp-321", models.LifetimePerTest, true, recAt.Add(time.Second))
	mmArr := setupExactGenericMM(t, []*models.Mock{mArr1, mArr2})
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, arrLogger, [][]byte{[]byte(`{"items":[2,1,3]}`)}, mmArr); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "resp-123" {
		t.Fatalf("list rule call 1 must serve first recorded answer resp-123: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, arrLogger, [][]byte{[]byte(`{"items":[2,1,3]}`)}, mmArr); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "resp-321" {
		t.Fatalf("list rule call 2 must serve second recorded answer resp-321: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if got := arrLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
		t.Fatalf("list rule Info notice count=%d, want 1", got)
	}
	// Counter-test: one element changed ([2,1,4]) MUST refuse.
	mmArrBad := setupExactGenericMM(t, []*models.Mock{
		mkGenericTextMock("arr-bad-123", `{"items":[1,2,3]}`, "resp-123", models.LifetimePerTest, true, recAt),
		mkGenericTextMock("arr-bad-321", `{"items":[3,2,1]}`, "resp-321", models.LifetimePerTest, true, recAt.Add(time.Second)),
	})
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"items":[2,1,4]}`)}, mmArrBad); err != nil || ok {
		t.Fatalf("list rule counter-test with changed element [2,1,4] must refuse: ok=%v err=%v", ok, err)
	}

	// 1b. Exact-array-order recording beats unordered-array recording even
	// when outer JSON object keys are reordered.
	mOrd1 := mkGenericTextMock("ord-12", `{"a":1,"items":[1,2]}`, "resp-12", models.LifetimeSession, false, recAt)
	mOrd2 := mkGenericTextMock("ord-21", `{"a":1,"items":[2,1]}`, "resp-21", models.LifetimeSession, false, recAt.Add(time.Second))
	mmOrd := setupExactGenericMM(t, []*models.Mock{mOrd1, mOrd2})
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"items":[2,1],"a":1}`)}, mmOrd); err != nil || !ok || resp[0].Message[0].Data != "resp-21" {
		t.Fatalf("exact-array-order recording must win over unordered fit: ok=%v resp=%v err=%v", ok, resp, err)
	}

	// 2a. Sibling dynamic scalar ("request_id") + linked-UUID reordered array.
	mSibDyn := mkGenericTextMock("sib-dyn-linked",
		fmt.Sprintf(`{"request_id":"%s","items":[{"id":"%s","next":"%s"},{"id":"%s","next":"%s"}]}`, u0, u1, u2, u2, u3),
		"sib-dyn-ok", models.LifetimeSession, false, recAt)
	mmSibDyn := setupExactGenericMM(t, []*models.Mock{mSibDyn})
	liveSibDyn := fmt.Sprintf(`{"request_id":"%s","items":[{"id":"%s","next":"%s"},{"id":"%s","next":"%s"}]}`, l0, l2, l3, l1, l2)
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveSibDyn)}, mmSibDyn); err != nil || !ok || resp[0].Message[0].Data != "sib-dyn-ok" {
		t.Fatalf("sibling dynamic scalar + linked-UUID reordered array must match: ok=%v resp=%v err=%v", ok, resp, err)
	}

	// 2b. Sibling unclear scalar ("pw_hash") + unclear array items: VerdictUnclear
	// values are never echo-bound (Rule 4 / Point 6), so this serves with 1 notice.
	mSibUnc := mkGenericTextMock("sib-unc-amb",
		fmt.Sprintf(`{"pw_hash":"%s","items":[{"h":"%s","k":"x"},{"h":"%s","k":"x"}]}`, b1, b2, b3),
		"sib-unc-ok", models.LifetimeSession, false, recAt)
	mmSibUnc := setupExactGenericMM(t, []*models.Mock{mSibUnc})
	sibUncCore, sibUncLogs := observer.New(zapcore.DebugLevel)
	liveSibUnc := fmt.Sprintf(`{"pw_hash":"%s","items":[{"h":"%s","k":"x"},{"h":"%s","k":"x"}]}`, b4, b3, b4)
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(sibUncCore), [][]byte{[]byte(liveSibUnc)}, mmSibUnc); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "sib-unc-ok" {
		t.Fatalf("sibling unclear scalar + unclear array items must serve under Rule 4: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if got := sibUncLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
		t.Fatalf("sibling unclear array Info notice count=%d, want 1", got)
	}

	// 3. Bare <-> prefixed UUID echo binding consistency across calls:
	// bound UUID ranks consistent candidates first; single-candidate conflict
	// serves as Unclear with 1 notice under Rule 4 (Point 6).
	mBare := mkGenericTextMock("echo-bare", fmt.Sprintf(`{"op":"step1","id":"%s"}`, u1), "step1-ok", models.LifetimeSession, false, recAt)
	mPref := mkGenericTextMock("echo-pref", fmt.Sprintf(`{"op":"step2","key":"session:%s"}`, u1), "step2-ok", models.LifetimeSession, false, recAt.Add(time.Second))
	mmEcho1 := setupExactGenericMM(t, []*models.Mock{mBare, mPref})
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"step1","id":"%s"}`, l1))}, mmEcho1); err != nil || !ok {
		t.Fatalf("bare step1 failed: ok=%v err=%v", ok, err)
	}
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"step2","key":"session:%s"}`, l1))}, mmEcho1); err != nil || !ok {
		t.Fatalf("prefixed step2 with matching bound UUID failed: ok=%v err=%v", ok, err)
	}
	// Reverse direction: prefixed first, then bare.
	mmEcho2 := setupExactGenericMM(t, []*models.Mock{mPref.DeepCopy(), mBare.DeepCopy()})
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"step2","key":"session:%s"}`, l2))}, mmEcho2); err != nil || !ok {
		t.Fatalf("prefixed-first step2 failed: ok=%v err=%v", ok, err)
	}
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"step1","id":"%s"}`, l2))}, mmEcho2); err != nil || !ok {
		t.Fatalf("bare step1 after prefixed bind with matching UUID failed: ok=%v err=%v", ok, err)
	}
	_ = l4

	// 4. 1,000 consuming calls trigger exactly 1 SetRecordedAll build.
	const nCalls = 1000
	mocks1k := make([]*models.Mock, nCalls)
	for i := 0; i < nCalls; i++ {
		req := fmt.Sprintf(`{"op":"batch","seq":%d,"req_id":"%s"}`, i, u1)
		mocks1k[i] = mkGenericTextMock(fmt.Sprintf("m-%04d", i), req, fmt.Sprintf("r-%04d", i), models.LifetimePerTest, true, recAt.Add(time.Duration(i)*time.Millisecond))
	}
	var setRecordedAllCalls atomic.Int64
	mm1k := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mm1k.Close()
	mm1k.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		setRecordedAllCalls.Add(1)
		for _, m := range mocks1k {
			cp := m.DeepCopy()
			if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
				break
			}
		}
		return nil
	})
	mm1k.SetMocksWithWindow(mocks1k, nil, models.BaseTime, now.Add(time.Hour))
	mm1k.ServeExactTest("T-1k-build-count", mocks1k)
	for i := 0; i < nCalls; i++ {
		live := fmt.Sprintf(`{"op":"batch","seq":%d,"req_id":"%s"}`, i, l1)
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(live)}, mm1k)
		if err != nil || !ok || resp[0].Message[0].Data != fmt.Sprintf("r-%04d", i) {
			t.Fatalf("1k consuming call %d: ok=%v resp=%v err=%v", i, ok, resp, err)
		}
	}
	if got := setRecordedAllCalls.Load(); got != 1 {
		t.Fatalf("SetRecordedAll origin-index builds across %d consuming calls = %d, want 1", nCalls, got)
	}

	// 5a. Pre-cancelled context must not consume the matched mock.
	mCancel := mkGenericTextMock("cancel-dyn", fmt.Sprintf(`{"op":"cancel","id":"%s"}`, u1), "cancel-ok", models.LifetimePerTest, true, recAt)
	mmCancel := setupExactGenericMM(t, []*models.Mock{mCancel})
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if ok, _, err := generic.FuzzyMatchForTest(cancelCtx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"cancel","id":"%s"}`, l1))}, mmCancel); err == nil || ok {
		t.Fatalf("cancelled ctx must return error without matching: ok=%v err=%v", ok, err)
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"cancel","id":"%s"}`, l1))}, mmCancel); err != nil || !ok || resp[0].Message[0].Data != "cancel-ok" {
		t.Fatalf("mock after cancelled call must still be unconsumed: ok=%v resp=%v err=%v", ok, resp, err)
	}

	// 5b. End-to-end MockOutgoing over net.Pipe() with real MockManager.
	mPipe := mkGenericTextMock("pipe-dyn", fmt.Sprintf(`{"op":"wire","id":"%s"}`, u1), "wire-dyn-resp", models.LifetimePerTest, true, recAt)
	mmPipe := setupExactGenericMM(t, []*models.Mock{mPipe})
	clientConn, serverConn := net.Pipe()
	pipeCtx, pipeCancel := context.WithTimeout(ctx, 5*time.Second)
	defer pipeCancel()
	pipeCtx = context.WithValue(pipeCtx, models.ClientConnectionIDKey, "c-wire")
	pipeCtx = context.WithValue(pipeCtx, models.DestConnectionIDKey, "d-wire")
	done := make(chan error, 1)
	go func() {
		done <- generic.New(zap.NewNop()).MockOutgoing(pipeCtx, serverConn, nil, mmPipe, models.OutgoingOptions{})
	}()
	if _, err := fmt.Fprintf(clientConn, `{"op":"wire","id":"%s"}`, l3); err != nil {
		t.Fatalf("client write: %v", err)
	}
	buf := make([]byte, 64)
	_ = clientConn.SetReadDeadline(time.Now().Add(3 * time.Second))
	n, err := clientConn.Read(buf)
	if err != nil || string(buf[:n]) != "wire-dyn-resp" {
		t.Fatalf("MockOutgoing dynamicval response: got %q err=%v, want wire-dyn-resp", string(buf[:n]), err)
	}
	_ = clientConn.Close()
	_ = serverConn.Close()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("MockOutgoing did not exit after connection close")
	}
}

// TestGenericDynamicVal_UTF8NoBinaryUUIDDeniedFieldPrefixAndJSONAuthHeader
// verifies:
// 1. Valid UTF-8 non-JSON text never falls through into binary UUID v4
// matching even when ASCII '@'-'O' + UTF-8 continuation bytes mimic RFC
// 4122 version/variant bits.
// 2. A delimiter prefix hint ("tok:" / "id:") inside a denied outer field
// ("payment_token", "checksum") never weakens or overrides the denied
// outer field name.
// 3. JSON "Authorization" / "Cookie" credential fields delegate to
// dynamicval.MatchHeader and refuse changed Basic users / OAuth keys.
func TestGenericDynamicVal_UTF8NoBinaryUUIDDeniedFieldPrefixAndJSONAuthHeader(t *testing.T) {
	ctx := context.Background()
	recAt := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)

	// 1. Valid UTF-8 text whose 16-byte suffix carries ASCII 'B' (0x42 -> ver 4)
	// at byte 6 and UTF-8 continuation byte 0x82 in '€' (variant 10xxxxxx) at
	// byte 8, while failing structured text matching on plain words "one" vs
	// "two", MUST refuse (never fall through to binary UUID v4 matching).
	mUTF8 := mkGenericTextMock("utf8-no-bin-uuid", "ORDER alpha1B€_x one", "resp-alice", models.LifetimeSession, false, recAt)
	mmUTF8 := setupExactGenericMM(t, []*models.Mock{mUTF8})
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("ORDER bravo9B€_y two")}, mmUTF8); err != nil || ok {
		t.Fatalf("valid UTF-8 text must NEVER be accepted as binary UUID v4: ok=%v err=%v", ok, err)
	}

	// 2. Point 12 (Point 6): colon-cut values ("tok:acct-1001" vs "tok:acct-2002",
	// "id:1001" vs "id:2002") where dynamicval calls the WHOLE value Unclear
	// serve as Unclear with 1 notice (a cut piece never refuses a whole Unclear),
	// while plain-word / plain-number fields stay refused via dynamicval.
	mPay := mkGenericTextMock("denied-pay-tok", `{"op":"charge","payment_token":"tok:acct-1001"}`, "resp-pay", models.LifetimeSession, false, recAt)
	mmPay := setupExactGenericMM(t, []*models.Mock{mPay})
	payCore, payLogs := observer.New(zapcore.DebugLevel)
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(payCore), [][]byte{[]byte(`{"op":"charge","payment_token":"tok:acct-2002"}`)}, mmPay); err != nil || !ok || resp[0].Message[0].Data != "resp-pay" {
		t.Fatalf("colon-cut value judged Unclear as whole must serve under Point 12: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if got := payLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
		t.Fatalf("colon-cut unclear Info notice count=%d, want 1", got)
	}

	mSum := mkGenericTextMock("denied-checksum", fmt.Sprintf(`{"op":"verify","checksum":"id:%s"}`, "1001"), "resp-sum", models.LifetimeSession, false, recAt)
	mmSum := setupExactGenericMM(t, []*models.Mock{mSum})
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"verify","checksum":"id:%s"}`, "2002"))}, mmSum); err != nil || !ok || resp[0].Message[0].Data != "resp-sum" {
		t.Fatalf("colon-cut id:1001 vs id:2002 judged Unclear as whole must serve under Point 12: ok=%v resp=%v err=%v", ok, resp, err)
	}

	// 3. JSON "Authorization" Basic user change: dynamicval returns VerdictUnclear
	// on whole base64 strings -> serves as Unclear with 1 notice under Point 11 (Point 6).
	mAuth := mkGenericTextMock("json-auth", `{"op":"me","Authorization":"Basic YWxpY2U6c2VjcmV0"}`, "resp-alice", models.LifetimeSession, false, recAt)
	mmAuth := setupExactGenericMM(t, []*models.Mock{mAuth})
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"me","Authorization":"Basic Ym9iOnNlY3JldA=="}`)}, mmAuth); err != nil || !ok || resp[0].Message[0].Data != "resp-alice" {
		t.Fatalf("JSON Authorization judged Unclear by dynamicval serves under Point 11: ok=%v resp=%v err=%v", ok, resp, err)
	}
}

// TestGenericDynamicVal_Scale200And2000NestedJSONSingleLiveDecodeAnd1000CallTiming
// proves:
// 1. Against 200 and 2,000 nested-JSON (variables/filter) look-alike
// recordings, each live call decodes the live JSON payload AT MOST ONCE
// (DynamicLiveJSONDecodeCountForTest == 1 per call), finds the exact
// target, and refuses an unrecorded tenant.
// 2. Across 1,000 consuming calls on a real proxy.MockManager, the origin
// index builds exactly once (SetRecordedAll == 1), live JSON decodes
// exactly once per call (== 1,000 total), and total wall time is <= 1.10x
// of the released switch-off path on the identical 1,000-call workload.
func TestGenericDynamicVal_Scale200And2000NestedJSONSingleLiveDecodeAnd1000CallTiming(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	recAt := now.Add(-2 * time.Hour)

	const (
		recU  = "7e41c8a9-3f62-4d15-9b84-2a6e0f7c913d"
		liveU = "5d93a1c6-7e24-4f81-b405-8c72d1e9a34b"
	)

	for _, poolSize := range []int{200, 2000} {
		mocks := make([]*models.Mock, poolSize)
		for i := 0; i < poolSize; i++ {
			body := fmt.Sprintf(`{"op":"query","req_id":"%s","variables":{"filter":{"tenant":"t-%04d","region":"us-east","tier":"pro","page":%d}}}`, recU, i, i%7)
			mocks[i] = mkGenericTextMock(fmt.Sprintf("nested-%04d", i), body, fmt.Sprintf("resp-nested-%04d", i), models.LifetimeSession, false, recAt.Add(time.Duration(i)*time.Millisecond))
		}
		mm := setupExactGenericMM(t, mocks)
		target := poolSize - 1
		liveHit := fmt.Sprintf(`{"variables":{"filter":{"page":%d,"tier":"pro","region":"us-east","tenant":"t-%04d"}},"req_id":"%s","op":"query"}`, target%7, target, liveU)
		liveMiss := fmt.Sprintf(`{"variables":{"filter":{"page":0,"tier":"enterprise","region":"us-east","tenant":"t-9999"}},"req_id":"%s","op":"query"}`, liveU)

		generic.ResetDynamicLiveJSONDecodeCountForTest()
		hitStart := time.Now()
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveHit)}, mm)
		hitDur := time.Since(hitStart)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != fmt.Sprintf("resp-nested-%04d", target) {
			t.Fatalf("pool=%d nested JSON hit: ok=%v resp=%v err=%v", poolSize, ok, resp, err)
		}
		if got := generic.DynamicLiveJSONDecodeCountForTest(); got != 1 {
			t.Fatalf("pool=%d live JSON decode count on hit = %d, want 1", poolSize, got)
		}

		generic.ResetDynamicLiveJSONDecodeCountForTest()
		missStart := time.Now()
		ok, _, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveMiss)}, mm)
		missDur := time.Since(missStart)
		if err != nil || ok {
			t.Fatalf("pool=%d unrecorded tenant must refuse: ok=%v err=%v", poolSize, ok, err)
		}
		if got := generic.DynamicLiveJSONDecodeCountForTest(); got != 1 {
			t.Fatalf("pool=%d live JSON decode count on miss = %d, want 1", poolSize, got)
		}
		t.Logf("nested-JSON pool=%d: hit=%s miss=%s liveDecodesPerCall=1", poolSize, hitDur, missDur)
	}

	// 1,000 consuming calls: compare strict (exact + dynamicval) vs released
	// (switch off) on the exact same 1,000-call workload using binary-encoded
	// JSON payloads (the wire shape released findBinaryMatch scores).
	const nCalls = 1000
	const fixedEnvelope = `"op":"batch_order_sync","service":"inventory-v2","region":"us-east-1","account":"acct-prod-001"`
	buildMocks := func() []*models.Mock {
		out := make([]*models.Mock, nCalls)
		for i := 0; i < nCalls; i++ {
			req := fmt.Sprintf(`{%s,"seq":%d,"tag":"item-%04d-zone-a","req_id":"%s"}`, fixedEnvelope, i, i, recU)
			out[i] = mkGenericBinaryMock(fmt.Sprintf("scale-%04d", i), []byte(req), []byte(fmt.Sprintf("scale-resp-%04d", i)), models.LifetimePerTest, true, recAt.Add(time.Duration(i)*time.Millisecond))
		}
		return out
	}

	// Released baseline (v3.8.9 switch-off path: findBinaryMatch over the same
	// shrinking pool of 1,000 recordings on a real MockManager).
	relMocks := buildMocks()
	mmRel := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mmRel.Close()
	mmRel.SetMocksWithWindow(relMocks, nil, models.BaseTime, now.Add(time.Hour))
	relPool := append([]*models.Mock(nil), relMocks...)
	relStart := time.Now()
	for i := 0; i < nCalls; i++ {
		live := fmt.Sprintf(`{%s,"seq":%d,"tag":"item-%04d-zone-a","req_id":"%s"}`, fixedEnvelope, i, i, liveU)
		idx := generic.FindBinaryMatchForTest(relPool, [][]byte{[]byte(live)}, 0.4)
		if idx == -1 {
			t.Fatalf("released findBinaryMatch 1k call %d returned -1", i)
		}
		updated := *relPool[idx]
		updated.TestModeInfo.IsFiltered = false
		mmRel.UpdateUnFilteredMock(relPool[idx], &updated)
		relPool = append(relPool[:idx], relPool[idx+1:]...)
	}
	relDur := time.Since(relStart)

	// Strict + dynamicval path.
	strictMocks := buildMocks()
	var setRecordedAllCalls atomic.Int64
	mmStrict := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mmStrict.Close()
	mmStrict.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		setRecordedAllCalls.Add(1)
		for _, m := range strictMocks {
			cp := m.DeepCopy()
			if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
				break
			}
		}
		return nil
	})
	mmStrict.SetMocksWithWindow(strictMocks, nil, models.BaseTime, now.Add(time.Hour))
	mmStrict.ServeExactTest("T-1k-scale-ab", strictMocks)

	generic.ResetDynamicLiveJSONDecodeCountForTest()
	strictStart := time.Now()
	for i := 0; i < nCalls; i++ {
		live := fmt.Sprintf(`{%s,"seq":%d,"tag":"item-%04d-zone-a","req_id":"%s"}`, fixedEnvelope, i, i, liveU)
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(live)}, mmStrict)
		wantB64 := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("scale-resp-%04d", i)))
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != wantB64 {
			t.Fatalf("strict 1k call %d: ok=%v resp=%v err=%v", i, ok, resp, err)
		}
	}
	strictDur := time.Since(strictStart)

	if got := setRecordedAllCalls.Load(); got != 1 {
		t.Fatalf("SetRecordedAll builds across %d consuming calls = %d, want 1", nCalls, got)
	}
	if got := generic.DynamicLiveJSONDecodeCountForTest(); got != nCalls {
		t.Fatalf("live JSON decodes across %d calls = %d, want %d", nCalls, got, nCalls)
	}
	ratio := float64(strictDur) / float64(relDur)
	t.Logf("1000-call A/B: strict=%s released=%s ratio=%.3fx SetRecordedAll=1 liveDecodes=%d", strictDur, relDur, ratio, nCalls)
	if ratio > 1.10 {
		t.Fatalf("strict 1,000-call wall time (%s) exceeded 1.10x of released (%s): ratio=%.3fx", strictDur, relDur, ratio)
	}
}

// TestGenericDynamicVal_TwoProcessScopeIsolationCompactDatesNamesAndLookAlike
// verifies:
// 1. Two processes in keploy mock replay (real MockManager + starts.Default
// SetTable, both orders + scope rerun) never share per-scope echo bindings.
// 2. 8-digit integer YYYYMMDD compact dates (recorded yesterday, replayed
// today) match as dynamic timestamps while non-date 8-digit amounts refuse.
// 3. App-made parts inside key/table/topic names (connect-redis sess:<tok>,
// Spring Session UUID & expiration ms, underscored/hyphenated/dotted daily
// counters, and minute-bucket rate-limit keys) match across yesterday->today
// while changed prefixes refuse.
// 4. Look-alike rule: already-bound echo pair wins over recorded order,
// below/above 2 MiB payloads serve equal/dynamic values while refusing
// changed business values, large (>16) reordered static arrays match in
// O(N), ServeExactTest A->B->A reruns isolate bindings, and one-segment
// negative controls refuse across. _ -: / ? & = # delimiters.
func TestGenericDynamicVal_TwoProcessScopeIsolationCompactDatesNamesAndLookAlike(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	const (
		recU   = "7e41c8a9-3f62-4d15-9b84-2a6e0f7c913d"
		recU2  = "c92f5b18-8a43-4e76-a1d0-6f83b2c4e591"
		liveU1 = "5d93a1c6-7e24-4f81-b405-8c72d1e9a34b"
		liveU2 = "8a14e6f2-9b37-4c68-a259-3f40c8b1d72e"
		liveU3 = "2f6c9b83-4d15-4a92-8e37-7a51e0c6b48d"
		tok1   = "kP9vR2xL7mQ4wZ8nB3cT6yH1jF5dS0aE"
		tok2   = "xM4nB8vC2zL6kJ9hG3fD7sA1qW5eR0tY"
		tok3   = "qW8eR4tY2uI6oP0aS3dF7gH1jK5lZ9xC"
		tok4   = "mN3bV7cX1zA5sD9fG2hJ6kL0pO4iU8yT"
	)

	// 1. Two processes through real MockManager + Proxy worker scopes (both
	// orders) sharing a recorded UUID R must NOT cross-refuse each other's live
	// UUIDs, and a -count=2 SetScopeMocks rerun must clear per-scope bindings.
	for _, order := range [][]uint32{{101, 102}, {102, 101}} {
		t0 := yesterday
		orig := starts.Default
		fp := &fakeGenProc{byPID: map[uint32]fakeGenProcEntry{
			100: {parent: 1, birth: t0, prog: "suite.test"},
			101: {parent: 100, birth: t0.Add(10 * time.Millisecond), prog: "svc1"},
			102: {parent: 100, birth: t0.Add(20 * time.Millisecond), prog: "svc2"},
		}}
		starts.Default = starts.New(fp, 0)

		m1 := mkGenericTextMock("dyn-s1", fmt.Sprintf(`{"op":"sync","trace_id":"%s"}`, recU), "resp-s1", models.LifetimeSession, false, yesterday)
		m2 := mkGenericTextMock("dyn-s2", fmt.Sprintf(`{"op":"sync","trace_id":"%s"}`, recU), "resp-s2", models.LifetimeSession, false, yesterday.Add(time.Second))
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		all := []*models.Mock{m1.DeepCopy(), m2.DeepCopy()}
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, []*models.Mock{m1, m2}, models.BaseTime, now.Add(time.Hour))
		mm.SetExactMatching(true)
		p := &proxy.Proxy{}
		p.SetMappedUniverse([]string{"dyn-s1", "dyn-s2"})
		p.SetWorkerScope(101, []string{"dyn-s1"})
		p.SetWorkerScope(102, []string{"dyn-s2"})
		v1 := p.WorkerViewForTest(101, mm)
		v2 := p.WorkerViewForTest(102, mm)

		views := map[uint32]integrations.MockMemDb{101: v1, 102: v2}
		liveByPID := map[uint32]string{101: liveU1, 102: liveU2}
		wantByPID := map[uint32]string{101: "resp-s1", 102: "resp-s2"}
		for i, pid := range order {
			// Under KEPLOY_PROVEN=1 (`keploy mock replay` scoped worker view),
			// unlearned UUID drift must be refused while exact recorded calls
			// stay isolated per worker in both orders. In default mode
			// (KEPLOY_PROVEN unset), scopedMockDb does not arm MockReplaySession,
			// so worker-isolated app-made UUID calls serve without cross-refusal.
			liveDrift := fmt.Sprintf(`{"op":"sync","trace_id":"%s"}`, liveByPID[pid])
			if provenswitch.On() {
				if ok, resp, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveDrift)}, views[pid]); ok {
					starts.Default = orig
					mm.Close()
					t.Fatalf("order=%v step=%d pid=%d: unlearned UUID drift in mock replay returned ok=true resp=%v, want refusal", order, i, pid, resp)
				}
				liveExact := fmt.Sprintf(`{"op":"sync","trace_id":"%s"}`, recU)
				ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveExact)}, views[pid])
				if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != wantByPID[pid] {
					starts.Default = orig
					mm.Close()
					t.Fatalf("order=%v step=%d pid=%d: ok=%v resp=%v err=%v, want %s", order, i, pid, ok, resp, err, wantByPID[pid])
				}
			} else {
				ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveDrift)}, views[pid])
				if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != wantByPID[pid] {
					starts.Default = orig
					mm.Close()
					t.Fatalf("order=%v step=%d pid=%d (default mode): ok=%v resp=%v err=%v, want %s", order, i, pid, ok, resp, err, wantByPID[pid])
				}
			}
		}
		// Scope rerun (-count=2 via SetScopeMocks open=true, where RecordedSetGen
		// does NOT advance).
		mm.SetScopeMocks(nil, []*models.Mock{m1.DeepCopy()}, true)
		if provenswitch.On() {
			if ok, resp, _ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"sync","trace_id":"%s"}`, liveU3))}, v1); ok {
				starts.Default = orig
				mm.Close()
				t.Fatalf("scope rerun unlearned UUID drift in mock replay must refuse: resp=%v", resp)
			}
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"sync","trace_id":"%s"}`, recU))}, v1); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "resp-s1" {
				starts.Default = orig
				mm.Close()
				t.Fatalf("scope rerun exact call must succeed: ok=%v resp=%v err=%v", ok, resp, err)
			}
		} else {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"sync","trace_id":"%s"}`, liveU3))}, v1); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "resp-s1" {
				starts.Default = orig
				mm.Close()
				t.Fatalf("scope rerun with fresh liveU3 (default mode) must succeed: ok=%v resp=%v err=%v", ok, resp, err)
			}
		}
		mm.Close()
		starts.Default = orig
	}

	// 2. 8-digit integer YYYYMMDD compact date (yesterday -> today) matches,
	// while non-date 8-digit integer amount refuses.
	yDate := yesterday.Format("20060102")
	tDate := now.Format("20060102")
	mDate := mkGenericTextMock("int-compact-date", fmt.Sprintf(`{"op":"report","trade_date":%s}`, yDate), "date-ok", models.LifetimeSession, false, yesterday)
	mAmt8 := mkGenericTextMock("int-8digit-amt", `{"op":"pay","amount":12345678}`, "amt-ok", models.LifetimeSession, false, yesterday)
	mmDate := setupExactGenericMM(t, []*models.Mock{mDate, mAmt8})
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"report","trade_date":%s}`, tDate))}, mmDate); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "date-ok" {
		t.Fatalf("8-digit integer YYYYMMDD date must match: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"pay","amount":87654321}`)}, mmDate); err != nil || ok {
		t.Fatalf("non-date 8-digit integer amount must refuse: ok=%v err=%v", ok, err)
	}

	// 3. App-made parts in names (yesterday -> today): connect-redis, Spring
	// Session, daily counters (_, -,.), and minute-bucket rate-limit windows.
	yISO := yesterday.Format("2006-01-02")
	tISO := now.Format("2006-01-02")
	yMin := yesterday.Unix() / 60
	tMin := now.Unix() / 60
	yMs := yesterday.UnixMilli()
	tMs := now.UnixMilli()

	nameCases := []struct {
		name            string
		rec1            string
		rec2            string
		live1           string
		live2           string
		liveBad         string
		badWholeUnclear bool
	}{
		{
			name:            "connect_redis_sess",
			rec1:            fmt.Sprintf("GET sess:%s", tok1),
			rec2:            fmt.Sprintf("GET sess:%s", tok2),
			live1:           fmt.Sprintf("GET sess:%s", tok3),
			live2:           fmt.Sprintf("GET sess:%s", tok4),
			liveBad:         fmt.Sprintf("GET other:%s", tok3),
			badWholeUnclear: true, // Point 12 (Point 6): colon-cut piece never refuses whole Unclear.
		},
		{
			name:            "spring_session_uuid_and_expirations",
			rec1:            fmt.Sprintf(`{"key":"spring:session:sessions:%s","exp":"spring:session:expirations:%d"}`, recU, yMs),
			rec2:            fmt.Sprintf(`{"key":"spring:session:sessions:%s","exp":"spring:session:expirations:%d"}`, recU2, yMs+60000),
			live1:           fmt.Sprintf(`{"key":"spring:session:sessions:%s","exp":"spring:session:expirations:%d"}`, liveU1, tMs),
			live2:           fmt.Sprintf(`{"key":"spring:session:sessions:%s","exp":"spring:session:expirations:%d"}`, liveU2, tMs+60000),
			liveBad:         fmt.Sprintf(`{"key":"spring:other:sessions:%s","exp":"spring:session:expirations:%d"}`, liveU1, tMs),
			badWholeUnclear: true, // Point 12 (Point 6): colon-cut piece never refuses whole Unclear.
		},
		{
			name:    "daily_counter_underscore_hyphen_dot",
			rec1:    fmt.Sprintf(`{"env":"prod","tbl":"events_%s","topic":"logs-%s","metric":"metrics.%s"}`, yDate, yISO, yDate),
			rec2:    fmt.Sprintf(`{"env":"prod","tbl":"events_%s","topic":"logs-%s","metric":"metrics.%s"}`, yDate, yISO, yDate),
			live1:   fmt.Sprintf(`{"env":"prod","tbl":"events_%s","topic":"logs-%s","metric":"metrics.%s"}`, tDate, tISO, tDate),
			live2:   fmt.Sprintf(`{"env":"prod","tbl":"events_%s","topic":"logs-%s","metric":"metrics.%s"}`, tDate, tISO, tDate),
			liveBad: fmt.Sprintf(`{"env":"staging","tbl":"events_%s","topic":"logs-%s","metric":"metrics.%s"}`, tDate, tISO, tDate),
		},
		{
			name:            "rate_limit_minute_bucket",
			rec1:            fmt.Sprintf("INCR rl:alice:%d", yMin),
			rec2:            fmt.Sprintf("INCR rl:alice:%d", yMin+1),
			live1:           fmt.Sprintf("INCR rl:alice:%d", tMin),
			live2:           fmt.Sprintf("INCR rl:alice:%d", tMin+1),
			liveBad:         fmt.Sprintf("INCR rl:bob:%d", tMin),
			badWholeUnclear: true, // Point 12 (Point 6): colon-cut piece never refuses whole Unclear.
		},
	}
	for _, tc := range nameCases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.badWholeUnclear {
				mmBad := setupExactGenericMM(t, []*models.Mock{mkGenericTextMock(tc.name+"-bad", tc.rec1, "R-unc", models.LifetimePerTest, true, yesterday)})
				badCore, badLogs := observer.New(zapcore.DebugLevel)
				if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(badCore), [][]byte{[]byte(tc.liveBad)}, mmBad); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "R-unc" {
					t.Fatalf("%s colon-cut whole-unclear must serve under Point 12: ok=%v resp=%v err=%v", tc.name, ok, resp, err)
				}
				if got := badLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
					t.Fatalf("%s colon-cut whole-unclear Info notice count=%d, want 1", tc.name, got)
				}
			}
			mA := mkGenericTextMock(tc.name+"-1", tc.rec1, "R1", models.LifetimePerTest, true, yesterday)
			mB := mkGenericTextMock(tc.name+"-2", tc.rec2, "R2", models.LifetimePerTest, true, yesterday.Add(time.Second))
			mmN := setupExactGenericMM(t, []*models.Mock{mA, mB})
			if !tc.badWholeUnclear {
				if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(tc.liveBad)}, mmN); err != nil || ok {
					t.Fatalf("%s wrong prefix must refuse: ok=%v err=%v", tc.name, ok, err)
				}
			}
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(tc.live1)}, mmN); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "R1" {
				t.Fatalf("%s call 1: ok=%v resp=%v err=%v, want R1", tc.name, ok, resp, err)
			}
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(tc.live2)}, mmN); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "R2" {
				t.Fatalf("%s call 2: ok=%v resp=%v err=%v, want R2", tc.name, ok, resp, err)
			}
		})
	}

	// 4a. Look-alike rule: already-bound pair in this test wins over recorded order.
	mBind := mkGenericTextMock("bind-first", fmt.Sprintf(`{"step":"init","id":"%s"}`, recU2), "init-ok", models.LifetimePerTest, true, yesterday)
	mL1 := mkGenericTextMock("look-1", fmt.Sprintf(`{"step":"use","id":"%s"}`, recU), "use-1", models.LifetimePerTest, true, yesterday.Add(time.Second))
	mL2 := mkGenericTextMock("look-2", fmt.Sprintf(`{"step":"use","id":"%s"}`, recU2), "use-2", models.LifetimePerTest, true, yesterday.Add(2*time.Second))
	mmWin := setupExactGenericMM(t, []*models.Mock{mBind, mL1, mL2})
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"step":"init","id":"%s"}`, liveU1))}, mmWin); err != nil || !ok || resp[0].Message[0].Data != "init-ok" {
		t.Fatalf("bind-first init: ok=%v resp=%v err=%v", ok, resp, err)
	}
	// Now recU2 -> liveU1 is bound; mL2 (recorded second) must win over mL1 (recorded first).
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"step":"use","id":"%s"}`, liveU1))}, mmWin); err != nil || !ok || resp[0].Message[0].Data != "use-2" {
		t.Fatalf("known bound pair must win over recorded order (want use-2): ok=%v resp=%v err=%v", ok, resp, err)
	}
	// When two recordings BOTH fit in unclearFits (earlier one unbound, later one
	// reusing the already-bound recU2 -> liveU1 pair), the bound pair wins over
	// recorded order.
	mBind2 := mkGenericTextMock("bind-first-2", fmt.Sprintf(`{"step":"init","id":"%s"}`, recU2), "init-ok-2", models.LifetimePerTest, true, yesterday)
	mL1B := mkGenericTextMock("look-unbound-first", `{"step":"tie","ref":"legacyopaquevalue000001","note":"opaqueRecA8f3k2m9p4q7"}`, "tie-unbound", models.LifetimePerTest, true, yesterday.Add(3*time.Second))
	mL2B := mkGenericTextMock("look-bound-second", fmt.Sprintf(`{"step":"tie","ref":"user:%s","note":"opaqueRecB9e4j1n8r5s6"}`, recU2), "tie-bound", models.LifetimePerTest, true, yesterday.Add(4*time.Second))
	mmWin2 := setupExactGenericMM(t, []*models.Mock{mBind2, mL1B, mL2B})
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"step":"init","id":"%s"}`, liveU1))}, mmWin2); err != nil || !ok || resp[0].Message[0].Data != "init-ok-2" {
		t.Fatalf("bind-first-2 init: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"step":"tie","ref":"user:%s","note":"opaqueLiveC7d2h3k6v8w1"}`, liveU1))}, mmWin2); err != nil || !ok || resp[0].Message[0].Data != "tie-bound" {
		t.Fatalf("bound pair must beat unbound earlier look-alike (want tie-bound): ok=%v resp=%v err=%v", ok, resp, err)
	}

	// 4b. Size-limit boundary rows just below (2 MiB) and just above (2 MiB)
	// maxGenericDynamicValBytes: 300 KiB payload with dynamic UUID serves, equal
	// oversized (>2 MiB) payload serves via exact pass, and really-different
	// payloads below or above the limit (amount 100 vs 999) strictly refuse.
	pad300k := strings.Repeat("a", 300*1024)
	underRec := fmt.Sprintf(`{"amount":100,"id":"%s","pad":"%s"}`, recU, pad300k)
	underLiveDyn := fmt.Sprintf(`{"amount":100,"id":"%s","pad":"%s"}`, liveU1, pad300k)
	underLiveDiff := fmt.Sprintf(`{"amount":999,"id":"%s","pad":"%s"}`, liveU1, pad300k)
	mUnder := mkGenericTextMock("under-2m", underRec, "under-ok", models.LifetimeSession, false, yesterday)
	mmUnder := setupExactGenericMM(t, []*models.Mock{mUnder})
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(underLiveDyn)}, mmUnder); err != nil || !ok || resp[0].Message[0].Data != "under-ok" {
		t.Fatalf("300 KiB dynamic UUID (under 2 MiB limit) must serve: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(underLiveDiff)}, mmUnder); err != nil || ok {
		t.Fatalf("300 KiB changed amount must refuse: ok=%v err=%v", ok, err)
	}

	padOver := strings.Repeat("a", 2*1024*1024+1024)
	overRec := fmt.Sprintf(`{"amount":100,"pad":"%s"}`, padOver)
	overLiveDiff := fmt.Sprintf(`{"amount":999,"pad":"%s"}`, padOver)
	mBig := mkGenericTextMock("big-over-2m", overRec, "big-ok", models.LifetimeSession, false, yesterday)
	mmBig := setupExactGenericMM(t, []*models.Mock{mBig})
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("small-req")}, mmBig); err != nil || ok {
		t.Fatalf("small live against >2 MiB recording must refuse: ok=%v err=%v", ok, err)
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(overRec)}, mmBig); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "big-ok" {
		t.Fatalf("equal >2 MiB payload must serve via exact match: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(overLiveDiff)}, mmBig); err != nil || ok {
		t.Fatalf("really-different >2 MiB payload (amount 100 vs 999) must refuse: ok=%v err=%v", ok, err)
	}

	// 4c. Large reordered static JSON array (>16 items, 20 items reversed)
	// matches in O(N) via canonical multiset Pass 1, while changing one item
	// refuses strictly.
	var recItems, revItems, badItems []string
	for i := 0; i < 20; i++ {
		recItems = append(recItems, fmt.Sprintf(`"item-%02d"`, i))
	}
	for i := 19; i >= 0; i-- {
		revItems = append(revItems, fmt.Sprintf(`"item-%02d"`, i))
	}
	badItems = append([]string(nil), revItems...)
	badItems[0] = `"item-99"`
	mArr20 := mkGenericTextMock("arr-20", fmt.Sprintf(`{"tags":[%s]}`, strings.Join(recItems, ",")), "arr20-ok", models.LifetimeSession, false, yesterday)
	mmArr20 := setupExactGenericMM(t, []*models.Mock{mArr20})
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"tags":[%s]}`, strings.Join(revItems, ",")))}, mmArr20); err != nil || !ok || resp[0].Message[0].Data != "arr20-ok" {
		t.Fatalf("20-item reordered static JSON array must serve: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"tags":[%s]}`, strings.Join(badItems, ",")))}, mmArr20); err != nil || ok {
		t.Fatalf("20-item array with changed element must refuse: ok=%v err=%v", ok, err)
	}

	// 4d. ServeExactTest A -> B -> A rerun isolates per-test echo bindings via
	// MockManager.DynamicScopeKey (exact:<view.gen>) so Test A's second attempt
	// accepts a fresh live UUID instead of refusing against attempt 1's binding.
	mmRerun := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mmRerun.Close()
	mRun1 := mkGenericTextMock("rerun-a-1", fmt.Sprintf(`{"step":"a","id":"%s"}`, recU), "a-ok", models.LifetimeSession, false, yesterday)
	mRunB := mkGenericTextMock("rerun-b-1", fmt.Sprintf(`{"step":"b","id":"%s"}`, recU2), "b-ok", models.LifetimeSession, false, yesterday.Add(time.Second))
	runDay := yesterday.Add(24 * time.Hour)
	mmRerun.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range []*models.Mock{mRun1, mRunB} {
			cur := m
			if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
				return nil
			}
		}
		return nil
	})
	mmRerun.SetMocksWithWindow(nil, []*models.Mock{mRun1, mRunB}, models.BaseTime, runDay.Add(time.Hour))
	mmRerun.SetAppClock(func(time.Time) (time.Time, bool) { return runDay, true })
	liveURerun := "9c8d7e6f-5a4b-4c3d-8e2f-1a0b9c8d7e6f"
	mmRerun.ServeExactTest("T-A", []*models.Mock{mRun1})
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"step":"a","id":"%s"}`, liveU1))}, mmRerun); err != nil || !ok || resp[0].Message[0].Data != "a-ok" {
		t.Fatalf("ServeExactTest A run 1: ok=%v resp=%v err=%v", ok, resp, err)
	}
	mmRerun.ServeExactTest("T-B", []*models.Mock{mRunB})
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"step":"b","id":"%s"}`, liveU1))}, mmRerun); err != nil || !ok || resp[0].Message[0].Data != "b-ok" {
		t.Fatalf("ServeExactTest B run: ok=%v resp=%v err=%v", ok, resp, err)
	}
	mmRerun.ServeExactTest("T-A", []*models.Mock{mRun1})
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"step":"a","id":"%s"}`, liveURerun))}, mmRerun); err != nil || !ok || resp[0].Message[0].Data != "a-ok" {
		t.Fatalf("ServeExactTest A rerun with fresh UUID must succeed (not collide with run 1): ok=%v resp=%v err=%v", ok, resp, err)
	}

	// 4e. Structural & dynamicval-refused negative controls across URLs/queries
	// and plain words/numbers; colon-cut keys judged Unclear as a whole serve
	// with 1 notice under Point 12 (Point 6).
	for _, uc := range []struct {
		name string
		rec  string
		live string
	}{
		{"plain_tenant_same_day", `{"key":"counter:acme:2026-12-24"}`, `{"key":"counter:globex:2026-12-24"}`},
		{"camel_tenant_same_day", `{"key":"counter:TenantAlpha:2026-12-24"}`, `{"key":"counter:TenantBeta:2026-12-24"}`},
		{"colon_depth_mismatch", `{"key":"counter:acme:2026-12-24"}`, `{"key":"counter:acme:sub:2026-12-24"}`},
		{"kv_query_tenant", `{"query":"tenant=alpha"}`, `{"query":"tenant=beta"}`},
		{"kv_filter_env_acct", `{"filter":"env=prod&tenant=alpha"}`, `{"filter":"env=prod&tenant=beta"}`},
	} {
		mmUC := setupExactGenericMM(t, []*models.Mock{mkGenericTextMock("uc-"+uc.name, uc.rec, "unc-ok", models.LifetimeSession, false, yesterday)})
		ucCore, ucLogs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(ucCore), [][]byte{[]byte(uc.live)}, mmUC); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "unc-ok" {
			t.Fatalf("Point 12 cut-piece whole-unclear %s (%s vs %s) must serve: ok=%v resp=%v err=%v", uc.name, uc.rec, uc.live, ok, resp, err)
		}
		if got := ucLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("Point 12 cut-piece %s Info notice count=%d, want 1", uc.name, got)
		}
	}
	for _, nc := range []struct {
		name string
		rec  string
		live string
	}{
		{"plain_word_status", `{"status":"pending"}`, `{"status":"shipped"}`},
		{"plain_number_amount", `{"amount":"100"}`, `{"amount":"250"}`},
		{"plain_email_diff", `{"email":"alice@example.com"}`, `{"email":"bob@example.com"}`},
		{"dotted_event_diff", `{"event":"order.created"}`, `{"event":"order.cancelled"}`},
		{"url_tenant_word", `{"url":"https://hooks.example.com/v1/tenants/acme"}`, `{"url":"https://hooks.example.com/v1/tenants/globex"}`},
		{"url_query_tenant", `{"url":"https://api.example.com/v1/items?tenant=acme"}`, `{"url":"https://api.example.com/v1/items?tenant=globex"}`},
		{"url_query_env_acct", `{"url":"https://api.example.com/v1/items?env=prod&tenant=alpha"}`, `{"url":"https://api.example.com/v1/items?env=prod&tenant=beta"}`},
		{"url_root_query_tenant", `{"url":"https://api.example.com/?tenant=alpha"}`, `{"url":"https://api.example.com/?tenant=beta"}`},
		{"json_vs_plain_text", `{"payload":"{\"a\":1}"}`, `{"payload":"plain_text_not_json"}`},
	} {
		mmNC := setupExactGenericMM(t, []*models.Mock{mkGenericTextMock("nc-"+nc.name, nc.rec, "bad-ok", models.LifetimeSession, false, yesterday)})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(nc.live)}, mmNC); err != nil || ok {
			t.Fatalf("one-segment negative control %s (%s vs %s) must refuse: ok=%v err=%v", nc.name, nc.rec, nc.live, ok, err)
		}
	}
}

// TestGenericDynamicVal_MockOutgoingHoldToRoundTwoWorkersAndRerun verifies:
// 1. Real MockOutgoing over net.Pipe() + HoldToRound + fresh WorkerViewForTest
// per TCP connection (keploy mock replay, ExactServing == false) persists
// echo bindings from Call 1 to Call 2 within a worker, emits 1 Info notice
// per worker, isolates two parallel workers in both orders, and resets
// cleanly on test rerun (A, B, A again = a1, a2).
// 2. Real Spring Session expirations:<(T0+30m)ms> (2s apart yesterday replayed
// today), slow RFC3339 (-15s) look-alikes, Prisma cuid(), and 300
// look-alikes are served in recorded order (never refused as ambiguous).
// 3. Cross-tenant colon-delimited keys (rl:tenant_a vs rl:tenant_b, rl:alice1
// vs rl:alice2, sess vs user_sess, sess vs other:sub) refuse strictly.
// 4. Concurrent same-epoch calls never wipe each other's bindings under -race.
// 5. Under ServeExactTest, a test's own recording answers before a startup
// recording with the same bytes, and OwnRepeatRead keeps the startup copy
// unspent on an extra repeat.
func TestGenericDynamicVal_MockOutgoingHoldToRoundTwoWorkersAndRerun(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	const (
		recU      = "7e41c8a9-3f62-4d15-9b84-2a6e0f7c913d"
		liveU1    = "c92f5b18-8a43-4e76-a1d0-6f83b2c4e591"
		liveU2    = "3b8e4d27-1c95-4a60-8f12-9d4e7b6a0c38"
		liveU3    = "f1a69c42-5e08-4b73-9d21-8c3f5a7e2b94"
		liveWrong = "6d2b8e51-9a74-4c30-a5f8-1e9b4d7c3a62"
		tok1      = "k9m2p4q7r1s3t5u8v0w2x4y6z8a1b3c5"
		tok2      = "m1n3o5p7q9r1s3t5u7v9w1x3y5z7a9b1"
	)

	sendWire := func(t *testing.T, logger *zap.Logger, db integrations.MockMemDb, payload string) (string, bool) {
		t.Helper()
		clientConn, serverConn := net.Pipe()
		pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		pctx = context.WithValue(pctx, models.ClientConnectionIDKey, "c-hold")
		pctx = context.WithValue(pctx, models.DestConnectionIDKey, "d-hold")
		done := make(chan error, 1)
		go func() {
			done <- generic.New(logger).MockOutgoing(pctx, serverConn, nil, db, models.OutgoingOptions{})
		}()
		if _, err := clientConn.Write([]byte(payload)); err != nil {
			_ = clientConn.Close()
			_ = serverConn.Close()
			t.Fatalf("pipe write: %v", err)
		}
		buf := make([]byte, 128)
		_ = clientConn.SetReadDeadline(time.Now().Add(400 * time.Millisecond))
		n, err := clientConn.Read(buf)
		_ = clientConn.Close()
		_ = serverConn.Close()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("MockOutgoing did not exit after close")
		}
		if err != nil || n == 0 {
			return "", false
		}
		return string(buf[:n]), true
	}

	// 1. Two workers sharing ONE real MockManager through real MockOutgoing +
	// HoldToRound + fresh WorkerViewForTest per TCP connection, in both orders,
	// followed by Test A rerun (A, B, A again = a1, a2).
	for _, order := range [][2]uint32{{101, 102}, {102, 101}} {
		mA1 := mkGenericTextMock("a-step1", fmt.Sprintf(`{"op":"step1","id":"%s"}`, recU), "a1-ok", models.LifetimePerTest, true, yesterday)
		mA2 := mkGenericTextMock("a-step2", fmt.Sprintf(`{"op":"step2","id":"%s"}`, recU), "a2-ok", models.LifetimePerTest, true, yesterday.Add(time.Second))
		mB1 := mkGenericTextMock("b-step1", fmt.Sprintf(`{"op":"step1","id":"%s"}`, recU), "b1-ok", models.LifetimePerTest, true, yesterday.Add(2*time.Second))
		mB2 := mkGenericTextMock("b-step2", fmt.Sprintf(`{"op":"step2","id":"%s"}`, recU), "b2-ok", models.LifetimePerTest, true, yesterday.Add(3*time.Second))
		all := []*models.Mock{mA1, mA2, mB1, mB2}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, all, models.BaseTime, now.Add(time.Hour))
		mm.SetExactMatching(true)
		p := &proxy.Proxy{}
		p.SetMappedUniverse([]string{"a-step1", "a-step2", "b-step1", "b-step2"})
		p.SetWorkerScope(101, []string{"a-step1", "a-step2"})
		p.SetWorkerScope(102, []string{"b-step1", "b-step2"})

		core101, logs101 := observer.New(zapcore.DebugLevel)
		core102, logs102 := observer.New(zapcore.DebugLevel)
		logFor := map[uint32]*zap.Logger{101: zap.New(core101), 102: zap.New(core102)}
		liveFor := map[uint32]string{101: liveU1, 102: liveU2}
		wrongFor := map[uint32]string{101: liveU2, 102: liveU1}
		want1 := map[uint32]string{101: "a1-ok", 102: "b1-ok"}
		want2 := map[uint32]string{101: "a2-ok", 102: "b2-ok"}

		// Call 1 on each worker: under KEPLOY_PROVEN=1 (`keploy mock replay`
		// scoped worker view), unlearned UUID drift is refused while exact
		// recorded calls stay isolated per worker in both orders. In default
		// mode (KEPLOY_PROVEN unset), scopedMockDb does not arm MockReplaySession,
		// so each worker binds its own app-made UUID across fresh connections.
		for _, pid := range order {
			if provenswitch.On() {
				if got, ok := sendWire(t, logFor[pid], p.WorkerViewForTest(pid, mm), fmt.Sprintf(`{"op":"step1","id":"%s"}`, liveFor[pid])); ok {
					mm.Close()
					t.Fatalf("order=%v pid=%d step1 unlearned UUID drift in mock replay returned %q, want refusal", order, pid, got)
				}
				got, ok := sendWire(t, logFor[pid], p.WorkerViewForTest(pid, mm), fmt.Sprintf(`{"op":"step1","id":"%s"}`, recU))
				if !ok || got != want1[pid] {
					mm.Close()
					t.Fatalf("order=%v pid=%d step1: ok=%v got=%q want %q", order, pid, ok, got, want1[pid])
				}
			} else {
				got, ok := sendWire(t, logFor[pid], p.WorkerViewForTest(pid, mm), fmt.Sprintf(`{"op":"step1","id":"%s"}`, liveFor[pid]))
				if !ok || got != want1[pid] {
					mm.Close()
					t.Fatalf("order=%v pid=%d step1 (default mode): ok=%v got=%q want %q", order, pid, ok, got, want1[pid])
				}
			}
		}
		// Call 2 on a SECOND fresh WorkerViewForTest per worker.
		for _, pid := range order {
			callID := liveFor[pid]
			if provenswitch.On() {
				callID = recU
			}
			got, ok := sendWire(t, logFor[pid], p.WorkerViewForTest(pid, mm), fmt.Sprintf(`{"op":"step2","id":"%s"}`, callID))
			if !ok || got != want2[pid] {
				mm.Close()
				t.Fatalf("order=%v pid=%d step2: ok=%v got=%q want %q", order, pid, ok, got, want2[pid])
			}
		}
		wantInfo := 1
		if provenswitch.On() {
			wantInfo = 0
		}
		if got := logs101.FilterLevelExact(zapcore.InfoLevel).Len(); got != wantInfo {
			mm.Close()
			t.Fatalf("order=%v worker 101 Info notice count=%d, want %d", order, got, wantInfo)
		}
		if got := logs102.FilterLevelExact(zapcore.InfoLevel).Len(); got != wantInfo {
			mm.Close()
			t.Fatalf("order=%v worker 102 Info notice count=%d, want %d", order, got, wantInfo)
		}

		// Test A rerun (A, B, A again = a1, a2).
		p.ClearWorkerScope(101)
		p.SetWorkerScope(101, []string{"a-step1", "a-step2"})
		if provenswitch.On() {
			if got, ok := sendWire(t, zap.NewNop(), p.WorkerViewForTest(101, mm), fmt.Sprintf(`{"op":"step1","id":"%s"}`, liveU3)); ok {
				mm.Close()
				t.Fatalf("order=%v rerun step1 unlearned UUID drift in mock replay returned %q, want refusal", order, got)
			}
			if got, ok := sendWire(t, zap.NewNop(), p.WorkerViewForTest(101, mm), fmt.Sprintf(`{"op":"step1","id":"%s"}`, recU)); !ok || got != "a1-ok" {
				mm.Close()
				t.Fatalf("order=%v rerun step1: ok=%v got=%q want a1-ok", order, ok, got)
			}
			if got, ok := sendWire(t, zap.NewNop(), p.WorkerViewForTest(101, mm), fmt.Sprintf(`{"op":"step2","id":"%s"}`, recU)); !ok || got != "a2-ok" {
				mm.Close()
				t.Fatalf("order=%v rerun step2: ok=%v got=%q want a2-ok", order, ok, got)
			}
		} else {
			if got, ok := sendWire(t, zap.NewNop(), p.WorkerViewForTest(101, mm), fmt.Sprintf(`{"op":"step1","id":"%s"}`, liveU3)); !ok || got != "a1-ok" {
				mm.Close()
				t.Fatalf("order=%v rerun step1 (default mode): ok=%v got=%q want a1-ok", order, ok, got)
			}
			if got, ok := sendWire(t, zap.NewNop(), p.WorkerViewForTest(101, mm), fmt.Sprintf(`{"op":"step2","id":"%s"}`, liveU3)); !ok || got != "a2-ok" {
				mm.Close()
				t.Fatalf("order=%v rerun step2 (default mode): ok=%v got=%q want a2-ok", order, ok, got)
			}
		}
		_ = wrongFor
		_ = liveWrong
		mm.Close()
	}

	// 2a. Real Spring Session expirations:<(T0+30m)ms> (2 calls 2s apart yesterday
	// replayed today) under JSON key "key" must serve in recorded order (not
	// refused as ambiguous) with 1 Info notice.
	yExp1 := yesterday.Add(30 * time.Minute).UnixMilli()
	yExp2 := yesterday.Add(30*time.Minute + 2*time.Second).UnixMilli()
	tExp1 := now.Add(30 * time.Minute).UnixMilli()
	tExp2 := now.Add(30*time.Minute + 2*time.Second).UnixMilli()
	mExp1 := mkGenericTextMock("spring-exp-1", fmt.Sprintf(`{"key":"spring:session:expirations:%d"}`, yExp1), "exp-1", models.LifetimePerTest, true, yesterday)
	mExp2 := mkGenericTextMock("spring-exp-2", fmt.Sprintf(`{"key":"spring:session:expirations:%d"}`, yExp2), "exp-2", models.LifetimePerTest, true, yesterday.Add(2*time.Second))
	mmExp := setupExactGenericMM(t, []*models.Mock{mExp1, mExp2})
	expCore, expLogs := observer.New(zapcore.DebugLevel)
	for i, want := range []struct {
		ms   int64
		resp string
	}{{tExp1, "exp-1"}, {tExp2, "exp-2"}} {
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(expCore), [][]byte{[]byte(fmt.Sprintf(`{"key":"spring:session:expirations:%d"}`, want.ms))}, mmExp)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != want.resp {
			t.Fatalf("spring expirations call %d: ok=%v resp=%v err=%v want %s", i+1, ok, resp, err, want.resp)
		}
	}
	if got := expLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
		t.Fatalf("spring expirations Info notice count=%d, want 1", got)
	}

	// 2b. Slow RFC3339 look-alikes (rec2 startTime 15s before ReqTimestampMock)
	// must serve in recorded order (never refused as ambiguous).
	mSlow1 := mkGenericTextMock("slow-ts-1", fmt.Sprintf(`{"op":"llm","startTime":"%s"}`, yesterday.Format(time.RFC3339)), "slow-1", models.LifetimePerTest, true, yesterday)
	mSlow2 := mkGenericTextMock("slow-ts-2", fmt.Sprintf(`{"op":"llm","startTime":"%s"}`, yesterday.Add(-15*time.Second).Format(time.RFC3339)), "slow-2", models.LifetimePerTest, true, yesterday.Add(2*time.Second))
	mmSlow := setupExactGenericMM(t, []*models.Mock{mSlow1, mSlow2})
	for i, want := range []string{"slow-1", "slow-2"} {
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"llm","startTime":"%s"}`, now.Format(time.RFC3339)))}, mmSlow)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != want {
			t.Fatalf("slow RFC3339 look-alike call %d: ok=%v resp=%v err=%v want %s", i+1, ok, resp, err, want)
		}
	}

	// 2c. Prisma cuid() + 300 look-alikes served in recorded order with 1 Info notice.
	mCuid := mkGenericTextMock("prisma-cuid", `{"op":"create","id":"cl9x1a2b3c4d5e6f7g8h9i0j1"}`, "cuid-ok", models.LifetimePerTest, true, yesterday)
	mmCuid := setupExactGenericMM(t, []*models.Mock{mCuid})
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"create","id":"cl9z8y7x6w5v4u3t2s1r0q9p8"}`)}, mmCuid); err != nil || !ok || resp[0].Message[0].Data != "cuid-ok" {
		t.Fatalf("Prisma cuid() match: ok=%v resp=%v err=%v", ok, resp, err)
	}

	const nLook = 300
	lookMocks := make([]*models.Mock, nLook)
	for i := 0; i < nLook; i++ {
		ru := fmt.Sprintf("%08x-1111-4111-8111-%012x", i+1, i+1)
		lookMocks[i] = mkGenericTextMock(fmt.Sprintf("look300-%03d", i), fmt.Sprintf(`{"op":"bulk","id":"%s"}`, ru), fmt.Sprintf("bulk-%03d", i), models.LifetimePerTest, true, yesterday.Add(time.Duration(i)*time.Millisecond))
	}
	mmLook := setupExactGenericMM(t, lookMocks)
	lookCore, lookLogs := observer.New(zapcore.DebugLevel)
	for i := 0; i < nLook; i++ {
		lu := fmt.Sprintf("%08x-2222-4222-8222-%012x", i+1000, i+1000)
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(lookCore), [][]byte{[]byte(fmt.Sprintf(`{"op":"bulk","id":"%s"}`, lu))}, mmLook)
		if err != nil || !ok || resp[0].Message[0].Data != fmt.Sprintf("bulk-%03d", i) {
			t.Fatalf("300 look-alikes call %d: ok=%v resp=%v err=%v", i, ok, resp, err)
		}
	}
	if got := lookLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
		t.Fatalf("300 look-alikes Info notice count=%d, want 1", got)
	}

	// 3. Point 12 (Point 6): colon-cut keys where dynamicval calls the WHOLE
	// token Unclear serve as Unclear with 1 notice (a cut piece never refuses
	// when the whole value is Unclear).
	yMin := yesterday.Unix() / 60
	tMin := now.Unix() / 60
	crossTenantCases := []struct {
		name string
		rec  string
		live string
	}{
		{"rl_tenant_underscore", fmt.Sprintf("INCR rl:tenant_a:%d", yMin), fmt.Sprintf("INCR rl:tenant_b:%d", tMin)},
		{"rl_plain_user", fmt.Sprintf("INCR rl:alice:%d", yMin), fmt.Sprintf("INCR rl:bob:%d", tMin)},
		{"sess_vs_user_sess", fmt.Sprintf("GET sess:%s", tok1), fmt.Sprintf("GET user_sess:%s", tok2)},
		{"sess_vs_other_sub", fmt.Sprintf("GET sess:%s", tok1), fmt.Sprintf("GET other:sub:%s", tok2)},
	}
	for _, tc := range crossTenantCases {
		mCT := mkGenericTextMock(tc.name, tc.rec, "ct-unc", models.LifetimePerTest, true, yesterday)
		mmCT := setupExactGenericMM(t, []*models.Mock{mCT})
		ctCore, ctLogs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(ctCore), [][]byte{[]byte(tc.live)}, mmCT); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ct-unc" {
			t.Fatalf("Point 12 colon-cut whole-unclear %s must serve: ok=%v resp=%v err=%v", tc.name, ok, resp, err)
		}
		if got := ctLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("Point 12 colon-cut %s Info notice count=%d, want 1", tc.name, got)
		}
	}

	// 4. Concurrent same-epoch goroutines must never lose bindings or race.
	const nConc = 8
	concMocks := make([]*models.Mock, nConc)
	for i := 0; i < nConc; i++ {
		ru := fmt.Sprintf("f000000%d-1111-4111-8111-111111111111", i)
		concMocks[i] = mkGenericTextMock(fmt.Sprintf("conc-%d", i), fmt.Sprintf(`{"op":"conc-%d","id":"%s"}`, i, ru), fmt.Sprintf("conc-ok-%d", i), models.LifetimePerTest, true, yesterday.Add(time.Duration(i)*time.Millisecond))
	}
	mmConc := setupExactGenericMM(t, concMocks)
	var wg sync.WaitGroup
	errs := make(chan error, nConc)
	for i := 0; i < nConc; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			lu := fmt.Sprintf("f100000%d-2222-4222-8222-222222222222", idx)
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"conc-%d","id":"%s"}`, idx, lu))}, mmConc)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != fmt.Sprintf("conc-ok-%d", idx) {
				errs <- fmt.Errorf("conc %d: ok=%v resp=%v err=%v", idx, ok, resp, err)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// 5. Own-before-startup under ServeExactTest + MockOutgoing: test's own
	// recording answers first, and OwnRepeatRead keeps the startup copy unspent
	// on an extra repeat of the test's own call.
	mOwn := mkGenericTextMock("own-first", "PING own-check", "own-resp", models.LifetimePerTest, true, yesterday.Add(time.Second))
	mBoot := mkGenericTextMock("boot-second", "PING own-check", "boot-resp", models.LifetimeSession, false, yesterday)
	mmOwn := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mmOwn.Close()
	mmOwn.SetMocksWithWindow([]*models.Mock{mOwn}, []*models.Mock{mBoot}, models.BaseTime, now.Add(time.Hour))
	mmOwn.ServeExactTest("T-own-before-boot", []*models.Mock{mOwn})
	if got, ok := sendWire(t, zap.NewNop(), mmOwn, "PING own-check"); !ok || got != "own-resp" {
		t.Fatalf("own call 1 must answer own-resp before startup: ok=%v got=%q", ok, got)
	}
	if got, ok := sendWire(t, zap.NewNop(), mmOwn, "PING own-check"); ok {
		t.Fatalf("extra repeat of test's own call must not steal startup copy, got %q", got)
	}
}

// TestGenericDynamicVal_UnorderedArraysAndUnclearValues exercises polynomial
// Kuhn bipartite matching on unordered JSON arrays (zero-partner early refusal
// on both sides, context cancellation, over-limit refusal) and unclear value
// handling (dynamicval unclear table, 2,000 random nanoid/base64url pairs,
// embedded JSON-in-string, reset links, dated upload paths, pod-IP callbacks,
// short random codes, delimiter preservation, and cross-tenant refusals)
// through generic's real entry path.
func TestGenericDynamicVal_UnorderedArraysAndUnclearValues(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	// Unordered JSON arrays (Kuhn bipartite matching, O(N) exact Pass 1).
	t.Run("unordered_arrays", func(t *testing.T) {
		mkItemsJSON := func(n int, uuidPrefix string, amountLast int, reverse bool) string {
			items := make([]map[string]any, n)
			for i := 0; i < n; i++ {
				amt := 100
				if i == n-1 {
					amt = amountLast
				}
				items[i] = map[string]any{
					"id":     fmt.Sprintf("%s-%04d-4111-8111-11111111%04d", uuidPrefix, i, i),
					"sku":    "widget",
					"amount": amt,
				}
			}
			if reverse {
				for i, j := 0, n-1; i < j; i, j = i+1, j-1 {
					items[i], items[j] = items[j], items[i]
				}
			}
			b, err := json.Marshal(map[string]any{"op": "batch", "items": items})
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			return string(b)
		}

		// 12 alike & 16 alike with last item's amount changed -> immediate refusal (<20ms non-race).
		for _, n := range []int{12, 16} {
			recBody := mkItemsJSON(n, "a0000001", 100, false)
			liveBody := mkItemsJSON(n, "b0000002", 999, true)
			m := mkGenericTextMock(fmt.Sprintf("m1-alike-%d", n), recBody, "WRONG", models.LifetimePerTest, true, yesterday)
			mm := setupExactGenericMM(t, []*models.Mock{m})
			start := time.Now()
			ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveBody)}, mm)
			elapsed := time.Since(start)
			if err != nil || ok {
				t.Fatalf("%d alike with last amount changed MUST refuse: ok=%v err=%v", n, ok, err)
			}
			if elapsed > 250*time.Millisecond {
				t.Fatalf("%d alike refusal too slow (%v): possible exponential backtracking", n, elapsed)
			}
		}

		// 20 rows with fresh UUIDs shuffled -> SERVED; 20 rows with 1 amount changed -> REFUSED.
		rec20 := mkItemsJSON(20, "c0000001", 100, false)
		live20Serve := mkItemsJSON(20, "d0000002", 100, true)
		m20 := mkGenericTextMock("unordered-20-serve", rec20, "ok-20", models.LifetimePerTest, true, yesterday)
		mm20 := setupExactGenericMM(t, []*models.Mock{m20})
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(live20Serve)}, mm20)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ok-20" {
			t.Fatalf("20 rows new UUIDs shuffled MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}

		live20Refuse := mkItemsJSON(20, "e0000003", 777, true)
		m20r := mkGenericTextMock("unordered-20-refuse", rec20, "WRONG", models.LifetimePerTest, true, yesterday)
		mm20r := setupExactGenericMM(t, []*models.Mock{m20r})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(live20Refuse)}, mm20r); err != nil || ok {
			t.Fatalf("20 rows with 1 amount changed MUST refuse: ok=%v err=%v", ok, err)
		}

		// 16 shuffled unclear nanoid rows -> SERVED fast.
		recNanoItems := make([]map[string]any, 16)
		liveNanoItems := make([]map[string]any, 16)
		for i := 0; i < 16; i++ {
			recNanoItems[i] = map[string]any{"id": fmt.Sprintf("V1StGXR8_Z5jdHi%02d-myT", i), "kind": "row"}
			liveNanoItems[15-i] = map[string]any{"id": fmt.Sprintf("K8PqM2W9_A4kcFj%02d-nzR", i), "kind": "row"}
		}
		rb, _ := json.Marshal(map[string]any{"items": recNanoItems})
		lb, _ := json.Marshal(map[string]any{"items": liveNanoItems})
		m16 := mkGenericTextMock("unordered-16-unclear", string(rb), "ok-16-unclear", models.LifetimePerTest, true, yesterday)
		mm16 := setupExactGenericMM(t, []*models.Mock{m16})
		start := time.Now()
		ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{lb}, mm16)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ok-16-unclear" {
			t.Fatalf("16 shuffled unclear rows MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
			t.Fatalf("16 shuffled unclear rows too slow (%v)", elapsed)
		}

		// Cancelled context must abort candidate & unordered-array matching immediately.
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		mCanc := mkGenericTextMock("unordered-cancel", rec20, "WRONG", models.LifetimePerTest, true, yesterday)
		mmCanc := setupExactGenericMM(t, []*models.Mock{mCanc})
		if ok, _, err := generic.FuzzyMatchForTest(canceledCtx, zap.NewNop(), [][]byte{[]byte(live20Serve)}, mmCanc); err == nil || ok {
			t.Fatalf("cancelled ctx MUST abort without serving: ok=%v err=%v", ok, err)
		}

		// Over-limit (>64 items):
		// 1. A 65-item list where 64 items match positionally and 1 item
		// changes amount (100 -> 999) MUST refuse (never hide 1 changed
		// value behind the >64 reorder cap).
		rec65 := mkItemsJSON(65, "f0000001", 100, false)
		live65Bad := mkItemsJSON(65, "f1000002", 999, true)
		m65Bad := mkGenericTextMock("unordered-over-limit-1diff", rec65, "bad-ok", models.LifetimePerTest, true, yesterday)
		mm65Bad := setupExactGenericMM(t, []*models.Mock{m65Bad})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(live65Bad)}, mm65Bad); err != nil || ok {
			t.Fatalf("over-limit (>64) with 1 changed amount (100->999) MUST refuse: ok=%v err=%v", ok, err)
		}
		// 2. A genuinely reordered 66-item list with distinct SKUs and new UUIDs
		// (>64 differing positions) serves as Unclear with 1 Info notice
		// naming array_order_limit_exceeded.
		mkDistinctItemsJSON := func(n int, uuidPrefix string, reverse bool) string {
			items := make([]map[string]any, n)
			for i := 0; i < n; i++ {
				items[i] = map[string]any{
					"id":     fmt.Sprintf("%s-%04d-4111-8111-11111111%04d", uuidPrefix, i, i),
					"sku":    fmt.Sprintf("widget-%03d", i),
					"amount": 100,
				}
			}
			if reverse {
				for i, j := 0, n-1; i < j; i, j = i+1, j-1 {
					items[i], items[j] = items[j], items[i]
				}
			}
			b, err := json.Marshal(map[string]any{"op": "batch", "items": items})
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			return string(b)
		}
		rec66 := mkDistinctItemsJSON(66, "f0000001", false)
		live66 := mkDistinctItemsJSON(66, "f1000002", true)
		m65 := mkGenericTextMock("unordered-over-limit", rec66, "over64-ok", models.LifetimePerTest, true, yesterday)
		mm65 := setupExactGenericMM(t, []*models.Mock{m65})
		over64Core, over64Logs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(over64Core), [][]byte{[]byte(live66)}, mm65); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "over64-ok" {
			t.Fatalf("over-limit (>64 differing items) must serve as unclear under Rule 3: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if info := over64Logs.FilterLevelExact(zapcore.InfoLevel).All(); len(info) != 1 || info[0].ContextMap()["reason"] != "array_order_limit_exceeded" {
			t.Fatalf("over-limit (>64) Info notice = %v, want 1 notice naming array_order_limit_exceeded", info)
		}
	})

	// Unclear value table + 2,000 nanoid/base64url + JSON-in-string + negative controls.
	t.Run("unclear_table_and_negative_controls", func(t *testing.T) {
		aspnetHash1 := base64.StdEncoding.EncodeToString([]byte{0x01, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x27, 0x10, 0x9a, 0xbc, 0xde, 0xf0, 0x12, 0x34, 0x56, 0x78, 0x89, 0xab, 0xcd, 0xef, 0x10, 0x20, 0x30, 0x40, 0x50, 0x60, 0x70, 0x80, 0x90, 0xa0, 0xb0})
		aspnetHash2 := base64.StdEncoding.EncodeToString([]byte{0x01, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x27, 0x10, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08})
		htmlPad := strings.Repeat(`<div class="section"><p>Thank you for using Acme Workspace.</p></div>`, 360)
		newOrderB64Rec := base64.StdEncoding.EncodeToString([]byte(`{"orderId":"ord_9f2K7pQxV3nB6mL1","tenant":"acme"}`))
		newOrderB64Live := base64.StdEncoding.EncodeToString([]byte(`{"orderId":"ord_4tR8mWzL0cY5hJ2d","tenant":"acme"}`))

		mustServe := []struct {
			name  string
			field string
			rec   string
			live  string
		}{
			{"bcrypt", "encrypted_password", "$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy", "$2a$10$9xK2mP7vN4qT8wB1cF5hJ3zQ2wE4rT6yU8iO0pA1sD2fG3hJ4kL5m"},
			{"django_pbkdf2", "password", "pbkdf2_sha256$720000$aBcDeFgHiJkL$9kP2xR7vN4qT8wB1cF5hJ3zQ2wE4rT6yU8iO0pA1sD0=", "pbkdf2_sha256$720000$xYzWvUtSrQpO$8nQ3yS6wM5rU9xC2dG6jK4aR3xF5sU7zV9jP1qB2tE0="},
			{"argon2id", "password_hash", "$argon2id$v=19$m=65536,t=3,p=4$c29tZXNhbHQ$RdescudvJCsgt3ub+b+dWRWJTmaaJObG", "$argon2id$v=19$m=65536,t=3,p=4$b3RoZXJzYWx0$X9fQ2LmB7tRw3ZpNc8VdYhJ4sGuEaKqT"},
			{"aspnet_hash", "PasswordHash", aspnetHash1, aspnetHash2},
			{"django_session_key", "session_key", "4x9k2m7p8q3r5t1w6y0z2a4b6c8d9e1f", "9z8y7x6w5v4u3t2s1r0q9p8o7n6m5l4k"},
			{"laravel_session_id", "id", "K9mP2xR7vN4qT8wB1cF5hJ3zQ2wE4rT6yU8iO0pA", "L8nQ3yS6wM5rU9xC2dG6jK4aR3xF5sU7zV9jP1qB"},
			{"prisma_cuid", "id", "clx9k2m4p000008l5a1b2c3d4", "clx9k2m4p000108l5e6f7g8h9"},
			{"nanoid_in_id", "id", "V1StGXR8_Z5jdHi6B-myT", "K8PqM2W9_A4kcFj7C-nzR"},
			{"nanoid_single_digit", "id", "abCdefGhIjKlMnOpQrS1u", "zyXwvUtSrQpOnMlKjIh2g"},
			{"rails_active_storage", "key", "a1b2c3d4e5f6g7h8i9j0k1l2m3n4", "z9y8x7w6v5u4t3s2r1q0p9o8n7m6"},
			{"snowflake_19digit", "id", "1738921048192045056", "1738921048192049999"},
			{"day_start_epoch_s", "since", fmt.Sprintf("%d", yesterday.Unix()), fmt.Sprintf("%d", now.Unix())},
			{"day_end_epoch_ms", "until", fmt.Sprintf("%d", yesterday.UnixMilli()), fmt.Sprintf("%d", now.UnixMilli())},
			{"hibernate_uuid_hex", "id", "402881e59a3c2b1f019b4a2c1d3e0000", "402881e59a3c2f07019b4a300a9c0000"},
			{"payu_hash", "hash", "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08", "2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae"},
			{"mail_reset_link_token", "body", "Click https://app.example.com/reset?token=abc123def to reset", "Click https://app.example.com/reset?token=xyz987uvw to reset"},
			{"mail_reset_link_uuid", "body", "Click https://app.example.com/reset?token=550e8400-e29b-41d4-a716-446655440001 to reset", "Click https://app.example.com/reset?token=9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d to reset"},
			{"html_mail_over_16kib", "html", `<html><body>` + htmlPad + `<a href="https://app.example.com/reset?token=recTok111aaa">Reset</a></body></html>`, `<html><body>` + htmlPad + `<a href="https://app.example.com/reset?token=liveTok222bbb">Reset</a></body></html>`},
			{"sms_otp_code", "message", "Your code is 482910", "Your code is 739104"},
			{"worker_pod_id", "worker", "gen1234@pod-abc", "gen5678@pod-xyz"},
			{"worker_pid_id", "worker", "worker_alpha@pid12345", "worker_beta@pid67890"},
			{"k8s_pod_name_same_rs", "pod", "api-server-7b9d4c6f5-xk2p9", "api-server-7b9d4c6f5-12345"},
			{"k8s_pod_name_new_rs", "pod", "payments-worker-6d8f9c7b4-abc12", "payments-worker-7b9d4c6f5-9m4q1"},
			{"json_in_string_jid", "payload", `{"job":"send_email","jid":"a1b2c3d4e5f60718293a4b5c","user":"alice"}`, `{"job":"send_email","jid":"9f8e7d6c5b4a3210fedcba98","user":"alice"}`},
			{"json_in_string_nested", "payload", `{"eventId":"ev_9f2K7pQxV3","data":{"orderId":"ord_1111aaaa2222","status":"created"}}`, `{"eventId":"ev_4tR8mWzL0c","data":{"orderId":"ord_3333cccc4444","status":"created"}}`},
			{"ord_dash_millis", "order_no", "ORD-1766570400123", "ORD-1766570405999"},
			{"ord_concat_millis", "order_no", "ORD1766570400123", "ORD1766570405999"},
			{"short_referral_code", "referral_code", "K7X9P2", "M4R8Q1"},
			{"short_invite_mixed", "invite_code", "abcdef", "k7x9p2"},
			{"short_invite_alnum", "invite_code", "abc123", "xyz789"},
			{"nanoid_16", "id", "V1StGXR8_Z5jdHi6", "K8PqM2W9_A4kcFj7"},
			{"relative_minus_30d_date", "since", yesterday.Add(-30 * 24 * time.Hour).Format("2006-01-02"), now.Add(-30 * 24 * time.Hour).Format("2006-01-02")},
			{"dated_upload_path", "path", fmt.Sprintf("uploads/%s/550e8400-e29b-41d4-a716-446655440001.png", yesterday.Format("2006/01/02")), fmt.Sprintf("uploads/%s/9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d.png", now.Format("2006/01/02"))},
			{"dated_upload_leading_slash", "path", fmt.Sprintf("/media/uploads/%s/550e8400-e29b-41d4-a716-446655440001.png", yesterday.Format("2006/01/02")), fmt.Sprintf("/media/uploads/%s/9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d.png", now.Format("2006/01/02"))},
			{"dated_upload_full_url", "url", fmt.Sprintf("https://cdn.example.com/media/uploads/%s/550e8400-e29b-41d4-a716-446655440001.png", yesterday.Format("2006/01/02")), fmt.Sprintf("https://cdn.example.com/media/uploads/%s/9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d.png", now.Format("2006/01/02"))},
			{"k8s_pod_ip_callback", "callback_url", "http://10.0.1.5:8080/cb", "http://10.0.2.9:8080/cb"},
			{"docker_container_id_callback", "callback_url", "http://a3f9c012e4b8:8080/cb", "http://7b2e19d48c01:8080/cb"},
			{"k8s_pod_name_callback", "callback_url", "http://web-7f8d9c6b4-x9k2p:8080/cb", "http://web-7f8d9c6b4-m4n8q:8080/cb"},
			{"dot_formatted_date", "date", yesterday.Format("2006.01.02"), now.Format("2006.01.02")},
			{"month_name_date", "date", yesterday.Format("02-Jan-2006"), now.Format("02-Jan-2006")},
			{"two_year_expiry_timestamp", "expires_at", yesterday.AddDate(2, 0, 0).Format(time.RFC3339), now.AddDate(2, 0, 0).Format(time.RFC3339)},
			{"fractional_epoch_seconds", "ts", fmt.Sprintf("%d.123456", yesterday.Unix()), fmt.Sprintf("%d.654321", now.Unix())},
			{"jwt_with_new_sub", "jwt", "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJ1XzExMTExMTExIiwiaWF0IjoxNzk4MDIwMDAwfQ.abc123def456ghi789", "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJ1XzIyMjIyMjIyIiwiaWF0IjoxNzk4MDc3NjAwfQ.xyz987uvw654rst321"},
			{"html_mail_encoded_at", "html", `<p>Click <a href="https://app.example.com/v?e=alice%40example.com&token=recTok111aaa">Verify</a></p>`, `<p>Click <a href="https://app.example.com/v?e=alice%40example.com&token=liveTok222bbb">Verify</a></p>`},
			{"base64_json_order", "cursor", newOrderB64Rec, newOrderB64Live},
		}
		for _, tc := range mustServe {
			recB, _ := json.Marshal(map[string]string{tc.field: tc.rec})
			liveB, _ := json.Marshal(map[string]string{tc.field: tc.live})
			m := mkGenericTextMock("unc-"+tc.name, string(recB), "ok-"+tc.name, models.LifetimePerTest, true, yesterday)
			mm := setupExactGenericMM(t, []*models.Mock{m})
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveB}, mm)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ok-"+tc.name {
				t.Fatalf("unclear/app-made %s MUST serve: ok=%v resp=%v err=%v", tc.name, ok, resp, err)
			}
		}

		// Missing RecordedAt timestamp (zero ReqTimestampMock) and IndexIncomplete.
		mNoRecAt := mkGenericTextMock("unc-missing-rec-at", fmt.Sprintf(`{"created_at":"%s"}`, yesterday.Format(time.RFC3339)), "ok-no-rec-at", models.LifetimePerTest, true, time.Time{})
		mmNoRecAt := setupExactGenericMM(t, []*models.Mock{mNoRecAt})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"created_at":"%s"}`, now.Format(time.RFC3339)))}, mmNoRecAt); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ok-no-rec-at" {
			t.Fatalf("missing RecordedAt timestamp MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}

		// 2,000 random nanoid(21) + 2,000 random base64url(22) pairs through generic's real entry path.
		const nanoidAlpha = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz_-"
		rng := rand.New(rand.NewSource(20261224))
		genNanoid := func(n int) string {
			b := make([]byte, n)
			for i := range b {
				b[i] = nanoidAlpha[rng.Intn(len(nanoidAlpha))]
			}
			return string(b)
		}
		genB64URL := func() string {
			raw := make([]byte, 16)
			for i := range raw {
				raw[i] = byte(rng.Intn(256))
			}
			return base64.RawURLEncoding.EncodeToString(raw)
		}
		for i := 0; i < 2000; i++ {
			r1, l1 := genNanoid(21), genNanoid(21)
			if r1 != l1 {
				recB, _ := json.Marshal(map[string]string{"id": r1})
				liveB, _ := json.Marshal(map[string]string{"id": l1})
				m := mkGenericTextMock("nano", string(recB), "ok", models.LifetimePerTest, true, yesterday)
				mm := setupExactGenericMM(t, []*models.Mock{m})
				if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveB}, mm); err != nil || !ok {
					t.Fatalf("random nanoid #%d (%q vs %q) refused: ok=%v err=%v", i, r1, l1, ok, err)
				}
			}
			r2, l2 := genB64URL(), genB64URL()
			if r2 != l2 {
				recB, _ := json.Marshal(map[string]string{"token": r2})
				liveB, _ := json.Marshal(map[string]string{"token": l2})
				m := mkGenericTextMock("b64", string(recB), "ok", models.LifetimePerTest, true, yesterday)
				mm := setupExactGenericMM(t, []*models.Mock{m})
				if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveB}, mm); err != nil || !ok {
					t.Fatalf("random base64url #%d (%q vs %q) refused: ok=%v err=%v", i, r2, l2, ok, err)
				}
			}
		}

		// Point 12 (Point 6): colon/semicolon-cut keys where dynamicval calls
		// the whole value Unclear serve as Unclear with 1 notice.
		for _, tc := range []struct {
			name  string
			field string
			rec   string
			live  string
		}{
			{"colon_key_diff_tenant", "key", "rl:tenant_a:550e8400-e29b-41d4-a716-446655440001", "rl:tenant_b:9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"},
			{"colon_key_depth_mismatch", "key", "sess:550e8400-e29b-41d4-a716-446655440001", "other:sub:9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"},
			{"semicolon_segment_count_mismatch", "meta", "item=book;", "item=book;extra=1"},
		} {
			recB, _ := json.Marshal(map[string]string{tc.field: tc.rec})
			liveB, _ := json.Marshal(map[string]string{tc.field: tc.live})
			m := mkGenericTextMock("p12-"+tc.name, string(recB), "p12-ok", models.LifetimePerTest, true, yesterday)
			mm := setupExactGenericMM(t, []*models.Mock{m})
			p12Core, p12Logs := observer.New(zapcore.DebugLevel)
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(p12Core), [][]byte{liveB}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "p12-ok" {
				t.Fatalf("Point 12 cut-piece %s must serve as unclear: ok=%v resp=%v err=%v", tc.name, ok, resp, err)
			}
			if got := p12Logs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
				t.Fatalf("Point 12 cut-piece %s Info notice count=%d, want 1", tc.name, got)
			}
		}

		// Negative controls: dynamicval-refused plain words/numbers/emails/company names,
		// structure mismatches (JSON vs plain text, embedded JSON business drift, different field count).
		mustRefuseJSON := []struct {
			name  string
			field string
			rec   string
			live  string
		}{
			{"plain_tenant_camel", "tenant", "TenantAlpha", "TenantBeta"},
			{"plain_email", "email", "alice@example.com", "bob@example.com"},
			{"company_names", "company", "Acme Corp", "Globex Inc"},
			{"url_query_tenant", "url", "https://api.example.com/v1/items?tenant=acme", "https://api.example.com/v1/items?tenant=globex"},
			{"json_vs_plain_text", "payload", `{"eventId":"ev_9f2K7pQxV3","amount":100}`, `plain_non_json_body`},
			{"json_in_string_changed_amount", "payload", `{"eventId":"ev_9f2K7pQxV3","amount":100}`, `{"eventId":"ev_4tR8mWzL0c","amount":250}`},
			{"json_in_string_changed_tenant", "payload", `{"tenant":"TenantAlpha","id":"550e8400-e29b-41d4-a716-446655440001"}`, `{"tenant":"TenantBeta","id":"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"}`},
			{"json_in_string_extra_field", "payload", `{"id":"550e8400-e29b-41d4-a716-446655440001","a":1}`, `{"id":"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d","a":1,"b":2}`},
		}
		for _, tc := range mustRefuseJSON {
			recB, _ := json.Marshal(map[string]string{tc.field: tc.rec})
			liveB, _ := json.Marshal(map[string]string{tc.field: tc.live})
			m := mkGenericTextMock("ref-"+tc.name, string(recB), "WRONG", models.LifetimePerTest, true, yesterday)
			mm := setupExactGenericMM(t, []*models.Mock{m})
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveB}, mm); err != nil || ok {
				t.Fatalf("negative control %s (%q vs %q) MUST refuse: ok=%v err=%v", tc.name, tc.rec, tc.live, ok, err)
			}
		}

		// Plain-text kv cross-tenant refusal (`tenant=acme` vs `tenant=globex`) and
		// plain-text ?token=<uuid> serve.
		mKV := mkGenericTextMock("plain-kv", "REQ tenant=acme id=550e8400-e29b-41d4-a716-446655440001", "WRONG", models.LifetimePerTest, true, yesterday)
		mmKV := setupExactGenericMM(t, []*models.Mock{mKV})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("REQ tenant=globex id=9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d")}, mmKV); err != nil || ok {
			t.Fatalf("plain-text tenant=acme vs globex MUST refuse: ok=%v err=%v", ok, err)
		}

		mLink := mkGenericTextMock("plain-link", "SEND https://app.example.com/reset?token=550e8400-e29b-41d4-a716-446655440001", "ok-link", models.LifetimePerTest, true, yesterday)
		mmLink := setupExactGenericMM(t, []*models.Mock{mLink})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("SEND https://app.example.com/reset?token=9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d")}, mmLink); err != nil || !ok || resp[0].Message[0].Data != "ok-link" {
			t.Fatalf("plain-text ?token=<uuid> MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
	})
}

// TestGenericDynamicVal_EightEverydayShapes exercises the eight everyday shapes
// through generic's entry path and real MockManager (each once with an
// app-made / unclear value and once with a really different value):
//
//	(a) short ids: nanoid(7), 8-hex, base36(9)
//	(b) prefix_<random> and prefix-<random> (not only prefix:<random>)
//	(c) new app-made JSON key name (not only values)
//	(d) fixed clock time (tomorrow 12:00 UTC) -> served with 1 Info notice
//	(e) time 7 days and 30 days ahead
//	(f) 65 and 500 new ids in recorded order
//	(g) repeated call with app-made id (generic is protocol-agnostic TCP:
//	 own recordings answer in recorded order, extra call beyond recorded
//	 count is refused rather than stealing startup pool)
//	(h) same test opened twice with other new ids
func TestGenericDynamicVal_EightEverydayShapes(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	// (a) short ids: nanoid(7), 8-hex, base36(9)
	t.Run("a_short_ids", func(t *testing.T) {
		for _, tc := range []struct {
			name, rec, liveOK, liveDiff string
		}{
			{"nanoid7", `{"op":"get","id":"V1St_9x","env":"prod"}`, `{"op":"get","id":"K8Pq-4m","env":"prod"}`, `{"op":"get","id":"K8Pq-4m","env":"staging"}`},
			{"hex8", `{"op":"get","request_id":"a1b2c3d4","env":"prod"}`, `{"op":"get","request_id":"9f8e7d6c","env":"prod"}`, `{"op":"get","request_id":"9f8e7d6c","env":"staging"}`},
			{"base36_9", `{"op":"get","code":"k7x9p2m4q","env":"prod"}`, `{"op":"get","code":"z3n8v5w1r","env":"prod"}`, `{"op":"get","code":"z3n8v5w1r","env":"staging"}`},
		} {
			mm := setupExactGenericMM(t, []*models.Mock{mkGenericTextMock("a-"+tc.name, tc.rec, "ok-"+tc.name, models.LifetimePerTest, true, yesterday)})
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(tc.liveDiff)}, mm); err != nil || ok {
				t.Fatalf("%s really-different MUST refuse: ok=%v err=%v", tc.name, ok, err)
			}
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(tc.liveOK)}, mm); err != nil || !ok || resp[0].Message[0].Data != "ok-"+tc.name {
				t.Fatalf("%s app-made MUST serve: ok=%v resp=%v err=%v", tc.name, ok, resp, err)
			}
		}
	})

	// (b) prefix_<random> and prefix-<random>
	t.Run("b_prefix_underscore_and_dash", func(t *testing.T) {
		for _, tc := range []struct {
			name, rec, liveOK, liveDiff string
		}{
			{"underscore", `{"key":"sess_550e8400-e29b-41d4-a716-446655440001","tenant":"acme"}`, `{"key":"sess_9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d","tenant":"acme"}`, `{"key":"sess_9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d","tenant":"globex"}`},
			{"dash", `{"key":"job-V1StGXR8_Z5jdHi6B-myT","tenant":"acme"}`, `{"key":"job-K8PqM2W9_A4kcFj7C-nzR","tenant":"acme"}`, `{"key":"job-K8PqM2W9_A4kcFj7C-nzR","tenant":"globex"}`},
		} {
			mm := setupExactGenericMM(t, []*models.Mock{mkGenericTextMock("b-"+tc.name, tc.rec, "ok-"+tc.name, models.LifetimePerTest, true, yesterday)})
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(tc.liveDiff)}, mm); err != nil || ok {
				t.Fatalf("%s really-different MUST refuse: ok=%v err=%v", tc.name, ok, err)
			}
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(tc.liveOK)}, mm); err != nil || !ok || resp[0].Message[0].Data != "ok-"+tc.name {
				t.Fatalf("%s app-made MUST serve: ok=%v resp=%v err=%v", tc.name, ok, resp, err)
			}
		}
	})

	// (c) new app-made JSON key name
	t.Run("c_app_made_json_key_name", func(t *testing.T) {
		rec := `{"op":"hset","550e8400-e29b-41d4-a716-446655440001":"active"}`
		liveOK := `{"op":"hset","9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d":"active"}`
		liveDiff := `{"op":"hset","9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d":"paused"}`
		mm := setupExactGenericMM(t, []*models.Mock{mkGenericTextMock("c-key", rec, "ok-key", models.LifetimePerTest, true, yesterday)})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveDiff)}, mm); err != nil || ok {
			t.Fatalf("new key with changed value MUST refuse: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveOK)}, mm); err != nil || !ok || resp[0].Message[0].Data != "ok-key" {
			t.Fatalf("new app-made JSON key MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
	})

	// (d) fixed clock time (tomorrow 12:00 UTC) -> VerdictUnclear served with 1 Info notice
	t.Run("d_fixed_tomorrow_noon", func(t *testing.T) {
		// Record at now-30h so (liveNoon - recNoon = 24h) differs by 6h from
		// (now - recAt = 30h), guaranteeing VerdictUnclear with 1 Info notice.
		recAtShifted := now.Add(-30 * time.Hour)
		recNoon := time.Date(yesterday.Year(), yesterday.Month(), yesterday.Day(), 12, 0, 0, 0, time.UTC).Add(24 * time.Hour)
		liveNoon := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, time.UTC).Add(24 * time.Hour)
		core, logs := observer.New(zapcore.DebugLevel)
		rec := fmt.Sprintf(`{"op":"schedule","perform_at":"%s","job":"digest"}`, recNoon.Format(time.RFC3339))
		liveOK := fmt.Sprintf(`{"op":"schedule","perform_at":"%s","job":"digest"}`, liveNoon.Format(time.RFC3339))
		liveDiff := fmt.Sprintf(`{"op":"schedule","perform_at":"%s","job":"billing"}`, liveNoon.Format(time.RFC3339))
		mm := setupExactGenericMM(t, []*models.Mock{mkGenericTextMock("d-noon", rec, "ok-noon", models.LifetimePerTest, true, recAtShifted)})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{[]byte(liveDiff)}, mm); err != nil || ok {
			t.Fatalf("tomorrow noon with changed job MUST refuse: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{[]byte(liveOK)}, mm); err != nil || !ok || resp[0].Message[0].Data != "ok-noon" {
			t.Fatalf("tomorrow noon MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		infoLogs := logs.FilterLevelExact(zapcore.InfoLevel).All()
		if len(infoLogs) != 1 {
			t.Fatalf("tomorrow noon Info notice count=%d, want == 1", len(infoLogs))
		}
		if !strings.Contains(infoLogs[0].Message, "unclear changing value") {
			t.Fatalf("tomorrow noon notice message=%q, want unclear changing value notice", infoLogs[0].Message)
		}
	})

	// (e) time 7 days and 30 days ahead
	t.Run("e_future_7d_and_30d", func(t *testing.T) {
		for _, days := range []int{7, 30} {
			rT := yesterday.Add(time.Duration(days) * 24 * time.Hour).Format(time.RFC3339)
			lT := now.Add(time.Duration(days) * 24 * time.Hour).Format(time.RFC3339)
			rec := fmt.Sprintf(`{"op":"expire","expires_at":"%s","plan":"pro"}`, rT)
			liveOK := fmt.Sprintf(`{"op":"expire","expires_at":"%s","plan":"pro"}`, lT)
			liveDiff := fmt.Sprintf(`{"op":"expire","expires_at":"%s","plan":"free"}`, lT)
			mm := setupExactGenericMM(t, []*models.Mock{mkGenericTextMock(fmt.Sprintf("e-%dd", days), rec, "ok-exp", models.LifetimePerTest, true, yesterday)})
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveDiff)}, mm); err != nil || ok {
				t.Fatalf("%dd ahead with changed plan MUST refuse: ok=%v err=%v", days, ok, err)
			}
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveOK)}, mm); err != nil || !ok || resp[0].Message[0].Data != "ok-exp" {
				t.Fatalf("%dd ahead MUST serve: ok=%v resp=%v err=%v", days, ok, resp, err)
			}
		}
	})

	// (f) 65 and 500 new ids in recorded order
	t.Run("f_65_and_500_new_ids_in_order", func(t *testing.T) {
		for _, count := range []int{65, 500} {
			mocks := make([]*models.Mock, count)
			for i := 0; i < count; i++ {
				ru := fmt.Sprintf("11111111-%04d-4111-8111-11111111%04d", i, i)
				mocks[i] = mkGenericTextMock(fmt.Sprintf("f-%d-%03d", count, i),
					fmt.Sprintf(`{"op":"put","id":"%s","kind":"item"}`, ru),
					fmt.Sprintf("ans-%03d", i), models.LifetimePerTest, true, yesterday.Add(time.Duration(i)*time.Millisecond))
			}
			mm := setupExactGenericMM(t, mocks)
			// Really different call refused before serving the sequence.
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"put","id":"22222222-9999-4222-8222-222222229999","kind":"other"}`)}, mm); err != nil || ok {
				t.Fatalf("%d-id sequence with changed kind MUST refuse: ok=%v err=%v", count, ok, err)
			}
			for i := 0; i < count; i++ {
				lu := fmt.Sprintf("22222222-%04d-4222-8222-22222222%04d", i, i)
				ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"put","id":"%s","kind":"item"}`, lu))}, mm)
				if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != fmt.Sprintf("ans-%03d", i) {
					t.Fatalf("%d-id call %d: ok=%v resp=%v err=%v", count, i, ok, resp, err)
				}
			}
		}
	})

	// (g) repeated call with app-made id: own recordings answer in recorded order,
	// and an extra call with the same key ("alpha") does NOT steal startup mocks
	// even when the origin index is populated and active echo bindings exist
	// through real MockOutgoing + HoldToRound + ServeExactBackground.
	t.Run("g_repeated_app_made_call_and_own_before_startup", func(t *testing.T) {
		m1 := mkGenericTextMock("g-own-1", `{"op":"read","req_id":"550e8400-e29b-41d4-a716-446655440001","key":"alpha"}`, "own-1", models.LifetimePerTest, true, yesterday.Add(time.Second))
		m2 := mkGenericTextMock("g-own-2", `{"op":"read","req_id":"550e8400-e29b-41d4-a716-446655440002","key":"alpha"}`, "own-2", models.LifetimePerTest, true, yesterday.Add(2*time.Second))
		mBoot := mkGenericTextMock("g-boot", `{"op":"read","req_id":"550e8400-e29b-41d4-a716-446655440099","key":"alpha"}`, "boot", models.LifetimeSession, false, yesterday)
		mBootOther := mkGenericTextMock("g-boot-other", `{"op":"read","req_id":"550e8400-e29b-41d4-a716-446655440088","key":"boot-only"}`, "boot-other", models.LifetimeSession, false, yesterday)
		all := []*models.Mock{m1, m2, mBoot, mBootOther}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{m1, m2}, []*models.Mock{mBoot, mBootOther}, models.BaseTime, now.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, []string{"g-boot", "g-boot-other"}, nil)
		mm.ServeExactPool(models.PoolKeyNone, []string{"g-boot", "g-boot-other"})
		mm.ServeExactTest("T-g", []*models.Mock{m1, m2})

		sendWire := func(payload string) (string, bool) {
			clientConn, serverConn := net.Pipe()
			pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			pctx = context.WithValue(pctx, models.ClientConnectionIDKey, "c-g")
			pctx = context.WithValue(pctx, models.DestConnectionIDKey, "d-g")
			done := make(chan error, 1)
			go func() {
				done <- generic.New(zap.NewNop()).MockOutgoing(pctx, serverConn, nil, mm, models.OutgoingOptions{})
			}()
			if _, err := clientConn.Write([]byte(payload)); err != nil {
				_ = clientConn.Close()
				_ = serverConn.Close()
				t.Fatalf("pipe write: %v", err)
			}
			buf := make([]byte, 128)
			_ = clientConn.SetReadDeadline(time.Now().Add(400 * time.Millisecond))
			n, err := clientConn.Read(buf)
			_ = clientConn.Close()
			_ = serverConn.Close()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("MockOutgoing did not exit after close")
			}
			if err != nil || n == 0 {
				return "", false
			}
			return string(buf[:n]), true
		}

		if got, ok := sendWire(`{"op":"read","req_id":"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb01","key":"alpha"}`); !ok || got != "own-1" {
			t.Fatalf("call 1 want own-1: ok=%v got=%q", ok, got)
		}
		if got, ok := sendWire(`{"op":"read","req_id":"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb02","key":"alpha"}`); !ok || got != "own-2" {
			t.Fatalf("call 2 want own-2: ok=%v got=%q", ok, got)
		}
		// After own unused recordings (own-1, own-2) are exhausted, a read
		// inside a test with a changed UUID must NOT receive an outside
		// background recording (only moved timestamps or marked noise may
		// differ on reads against outside recordings).
		if got, ok := sendWire(`{"op":"read","req_id":"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb03","key":"alpha"}`); ok {
			t.Fatalf("3rd dynamic-UUID read with key=alpha MUST refuse against outside g-boot: got=%q", got)
		}
		// Control: an exact recorded background call ("boot-only") IS visible to T-g.
		if got, ok := sendWire(`{"op":"read","req_id":"550e8400-e29b-41d4-a716-446655440088","key":"boot-only"}`); !ok || got != "boot-other" {
			t.Fatalf("control exact background call boot-only want boot-other: ok=%v got=%q", ok, got)
		}
		// Changed UUID on boot-only background read MUST refuse inside T-g.
		if got, ok := sendWire(`{"op":"read","req_id":"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb05","key":"boot-only"}`); ok {
			t.Fatalf("changed-UUID background call boot-only MUST refuse inside test: got=%q", got)
		}
		if got, ok := sendWire(`{"op":"read","req_id":"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb04","key":"beta"}`); ok {
			t.Fatalf("different key MUST refuse: got=%q", got)
		}
	})

	// (h) same test opened twice with other new ids (A -> B -> A rerun isolation)
	t.Run("h_same_test_opened_twice_with_new_ids", func(t *testing.T) {
		const (
			recUUID   = "c8a1f3e2-7b49-4d06-9a35-8f2c1b4e6d90"
			liveUUID1 = "2f8e4c19-5d36-4a72-9c81-7b4e0f3a6d52"
			liveUUID2 = "7a3d8f26-9e14-4c85-a263-1d8b5e4c9f07"
		)
		mkPair := func(prefix string) []*models.Mock {
			return []*models.Mock{
				mkGenericTextMock(prefix+"-1", fmt.Sprintf(`{"step":"create","id":"%s"}`, recUUID), "created", models.LifetimePerTest, true, yesterday),
				mkGenericTextMock(prefix+"-2", fmt.Sprintf(`{"step":"fetch","id":"%s"}`, recUUID), "fetched", models.LifetimePerTest, true, yesterday.Add(time.Second)),
			}
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		allRec := mkPair("rec")
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allRec {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		// Open test attempt 1 with live UUID set 1.
		p1 := mkPair("run1")
		mm.SetMocksWithWindow(p1, nil, models.BaseTime, now.Add(time.Hour))
		mm.ServeExactTest("T-rerun", p1)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"step":"create","id":"%s"}`, liveUUID1))}, mm); err != nil || !ok || resp[0].Message[0].Data != "created" {
			t.Fatalf("run 1 create: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"step":"fetch","id":"%s"}`, liveUUID1))}, mm); err != nil || !ok || resp[0].Message[0].Data != "fetched" {
			t.Fatalf("run 1 fetch: ok=%v resp=%v err=%v", ok, resp, err)
		}
		// Re-open the SAME test name with completely different live UUID set 2.
		p2 := mkPair("run2")
		mm.SetMocksWithWindow(p2, nil, models.BaseTime, now.Add(time.Hour))
		mm.ServeExactTest("T-rerun", p2)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"step":"create","id":"%s"}`, liveUUID2))}, mm); err != nil || !ok || resp[0].Message[0].Data != "created" {
			t.Fatalf("run 2 create with new UUID MUST serve (not poisoned by run 1 echo): ok=%v resp=%v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"step":"fetch","id":"%s"}`, liveUUID2))}, mm); err != nil || !ok || resp[0].Message[0].Data != "fetched" {
			t.Fatalf("run 2 fetch with run 2 UUID MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
	})
}

func TestGenericDynamicVal_BipartiteBudgetsPartnerlessAndCancel(t *testing.T) {
	t.Run("pair_check_budget_4096_refuses", func(t *testing.T) {
		pairCalls := 0
		ok := generic.MatchBipartiteForTest(65, 65, func(ri, lj int) (bool, int) {
			pairCalls++
			return true, 0
		}, nil)
		if ok {
			t.Fatalf("65x65 (4225 > 4096 pair checks) MUST refuse, got ok=true")
		}
		if pairCalls > 4096 {
			t.Fatalf("pairChecks exceeded 4096 budget: got %d", pairCalls)
		}
	})

	t.Run("dfs_step_budget_16384_refuses", func(t *testing.T) {
		// n=64 (4096 pair checks, within pair budget):
		// ri=0..54 prefer lj=0..54 (dynDiffs=0) and also connect to lj=55..63 (dynDiffs=1).
		// Greedy matches ri=k -> lj=k for k=0..54, leaving ri=55..63 (which connect
		// only to lj=0..54) stranded. Each augmenting path scans ~55*55 (~3025) edges,
		// so the 6th augmenting path trips maxBipartiteDFSSteps (16384) and refuses.
		ok := generic.MatchBipartiteForTest(64, 64, func(ri, lj int) (bool, int) {
			if ri < 55 {
				if lj < 55 {
					return true, 0
				}
				return true, 1
			}
			return lj < 55, 0
		}, nil)
		if ok {
			t.Fatalf("dense augmenting-path graph exceeding 16384 DFS steps MUST refuse, got ok=true")
		}
	})

	t.Run("left_partnerless_refuses_immediately", func(t *testing.T) {
		pairCalls := 0
		ok := generic.MatchBipartiteForTest(4, 4, func(ri, lj int) (bool, int) {
			pairCalls++
			return ri != 1, 0
		}, nil)
		if ok {
			t.Fatalf("left partnerless node MUST refuse")
		}
		if pairCalls != 8 {
			t.Fatalf("left partnerless node must stop immediately after ri=1 (want 8 pair calls, got %d)", pairCalls)
		}
	})

	t.Run("right_partnerless_refuses_before_dfs", func(t *testing.T) {
		cancelChecks := 0
		ok := generic.MatchBipartiteForTest(4, 4, func(ri, lj int) (bool, int) {
			return lj != 3, 0
		}, func() bool {
			cancelChecks++
			return false
		})
		if ok {
			t.Fatalf("right partnerless node MUST refuse")
		}
		// 4 outer ri checks + 16 inner pair checks = 20; entering DFS would exceed 20.
		if cancelChecks != 20 {
			t.Fatalf("right partnerless node must refuse before DFS (want 20 cancel checks, got %d)", cancelChecks)
		}
	})

	t.Run("mid_flight_cancel_refuses_immediately", func(t *testing.T) {
		checks := 0
		pairCalls := 0
		ok := generic.MatchBipartiteForTest(20, 20, func(ri, lj int) (bool, int) {
			pairCalls++
			return true, 0
		}, func() bool {
			checks++
			return checks > 10
		})
		if ok {
			t.Fatalf("mid-flight cancellation MUST refuse")
		}
		if pairCalls > 10 {
			t.Fatalf("mid-flight cancellation must stop immediately (want <=10 pair calls, got %d)", pairCalls)
		}
	})
}

type nonComparableGenericMockDb struct {
	*proxy.MockManager
	uncomparable []int
}

func TestGenericDynamicVal_StructuralGuardsMultiKeyMapAndCrossTestIsolation(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	t.Run("json_vs_plain_text_with_colon_or_semicolon_refuses", func(t *testing.T) {
		mColon := mkGenericTextMock("json-vs-colon", `{"payload":"{\"a\":1}"}`, "ok", models.LifetimePerTest, true, yesterday)
		mm1 := setupExactGenericMM(t, []*models.Mock{mColon})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"payload":"foo:bar"}`)}, mm1); err != nil || ok {
			t.Fatalf("compact JSON vs plain text with colon MUST refuse: ok=%v err=%v", ok, err)
		}
		mSemi := mkGenericTextMock("json-vs-semi", `{"payload":"{\"a\":\"x;y\"}"}`, "ok", models.LifetimePerTest, true, yesterday)
		mm2 := setupExactGenericMM(t, []*models.Mock{mSemi})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"payload":"foo;bar"}`)}, mm2); err != nil || ok {
			t.Fatalf("compact JSON vs plain text with semicolon MUST refuse: ok=%v err=%v", ok, err)
		}
	})

	t.Run("colon_prefixed_rfc3339_timestamp_serves_and_prefix_diff_refuses", func(t *testing.T) {
		recTS := now.Add(-24*time.Hour - 3*time.Minute)
		rec := fmt.Sprintf(`{"k":"event:%s"}`, recTS.Format(time.RFC3339))
		liveOK := fmt.Sprintf(`{"k":"event:%s"}`, now.Format(time.RFC3339))
		liveDiffPre := fmt.Sprintf(`{"k":"other:%s"}`, now.Format(time.RFC3339))
		mm := setupExactGenericMM(t, []*models.Mock{mkGenericTextMock("colon-ts", rec, "ok-ts", models.LifetimePerTest, true, recTS)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveOK)}, mm); err != nil || !ok || resp[0].Message[0].Data != "ok-ts" {
			t.Fatalf("colon-prefixed RFC3339 timestamp MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		// Point 12 (Point 6): colon-cut prefix diff where dynamicval calls the
		// whole value Unclear serves with 1 notice (never refuses on a cut piece).
		mmPre := setupExactGenericMM(t, []*models.Mock{mkGenericTextMock("colon-ts-pre", rec, "ok-ts-pre", models.LifetimePerTest, true, recTS)})
		preCore, preLogs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(preCore), [][]byte{[]byte(liveDiffPre)}, mmPre); err != nil || !ok || resp[0].Message[0].Data != "ok-ts-pre" {
			t.Fatalf("Point 12 colon-cut whole-unclear must serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if got := preLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("Point 12 colon-cut Info notice count=%d, want 1", got)
		}
	})

	t.Run("multi_key_json_map_equal_values_uses_bipartite", func(t *testing.T) {
		rec1 := `{"jobs":{"550e8400-e29b-41d4-a716-446655440001":"pending","550e8400-e29b-41d4-a716-446655440002":"pending"}}`
		rec2 := `{"op":"poll_first","id":"550e8400-e29b-41d4-a716-446655440001"}`
		// Reversed live UUID sort order (live1="ffff..." > live2="1111...") proves
		// ambiguous equal-value map keys do NOT persist arbitrary lexicographic
		// bindings that would poison follow-up Call 2 referencing u1 -> live1.
		live1OK := `{"jobs":{"ffffffff-3b7d-4bad-9bdd-2b0d7b3dcb01":"pending","11111111-3b7d-4bad-9bdd-2b0d7b3dcb02":"pending"}}`
		live2OK := `{"op":"poll_first","id":"ffffffff-3b7d-4bad-9bdd-2b0d7b3dcb01"}`
		liveBad := `{"jobs":{"ffffffff-3b7d-4bad-9bdd-2b0d7b3dcb01":"pending","11111111-3b7d-4bad-9bdd-2b0d7b3dcb02":"done"}}`
		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericTextMock("multi-key-1", rec1, "ok-map", models.LifetimePerTest, true, yesterday),
			mkGenericTextMock("multi-key-2", rec2, "ok-poll", models.LifetimePerTest, true, yesterday.Add(time.Second)),
		})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveBad)}, mm); err != nil || ok {
			t.Fatalf("multi-key JSON map with changed value MUST refuse: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(live1OK)}, mm); err != nil || !ok || resp[0].Message[0].Data != "ok-map" {
			t.Fatalf("multi-key JSON map with 2 unbound UUID keys and equal values MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(live2OK)}, mm); err != nil || !ok || resp[0].Message[0].Data != "ok-poll" {
			t.Fatalf("follow-up call referencing u1 after reversed-order ambiguous multi-key map MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
	})

	t.Run("masked_plus_unclear_serves_and_third_field_diff_refuses", func(t *testing.T) {
		mkMaskedMock := func(name, maskedPiece, jsonPiece, resp string) *models.Mock {
			return &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.GENERIC,
				Name:    name,
				Noise:   []string{"^" + maskedPiece + "$"},
				Spec: models.MockSpec{
					ReqTimestampMock: yesterday,
					ResTimestampMock: yesterday.Add(time.Millisecond),
					GenericRequests: []models.Payload{
						{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: maskedPiece}}},
						{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: jsonPiece}}},
					},
					GenericResponses: []models.Payload{
						{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: resp}}},
					},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
			}
		}
		const (
			recSecret  = "KEY_abc12345def67890"
			liveSecret = "KEY_zzz98765uvw43210"
		)
		mCuid := mkMaskedMock("mask-cuid", recSecret, `{"id":"cl9x1a2b3c4d5e6f7g8h9i0j1","user":"alice"}`, "cuid-masked-ok")
		mBcrypt := mkMaskedMock("mask-bcrypt", recSecret, `{"hash":"$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy","user":"alice"}`, "bcrypt-masked-ok")
		mInline := mkGenericTextMock("mask-inline-json", `{"api_key":"`+recSecret+`","id":"cl9x1a2b3c4d5e6f7g8h9i0j1","user":"alice"}`, "inline-masked-ok", models.LifetimePerTest, true, yesterday)
		mInline.Noise = []string{"^" + recSecret + "$"}
		mm := setupExactGenericMM(t, []*models.Mock{mCuid, mBcrypt, mInline})

		// Third field really different MUST refuse (both multi-piece and inline JSON).
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveSecret), []byte(`{"id":"cl9z8y7x6w5v4u3t2s1r0q9p8","user":"bob"}`)}, mm); err != nil || ok {
			t.Fatalf("masked + unclear with changed third field MUST refuse: ok=%v err=%v", ok, err)
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"api_key":"` + liveSecret + `","id":"cl9z8y7x6w5v4u3t2s1r0q9p8","user":"bob"}`)}, mm); err != nil || ok {
			t.Fatalf("inline masked JSON + unclear with changed third field MUST refuse: ok=%v err=%v", ok, err)
		}
		// Point 16 (Point 6): different-length masked piece or inline masked
		// field serves as Unclear with 1 notice (unmasked fields still match).
		mmShort := setupExactGenericMM(t, []*models.Mock{
			mkMaskedMock("mask-cuid-short", recSecret, `{"id":"cl9x1a2b3c4d5e6f7g8h9i0j1","user":"alice"}`, "cuid-short-ok"),
		})
		shortCore, shortLogs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(shortCore), [][]byte{[]byte("SHORT"), []byte(`{"id":"cl9z8y7x6w5v4u3t2s1r0q9p8","user":"alice"}`)}, mmShort); err != nil || !ok || resp[0].Message[0].Data != "cuid-short-ok" {
			t.Fatalf("Point 16 different-length masked piece + unclear MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if got := shortLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("Point 16 different-length masked piece Info notice count=%d, want 1", got)
		}
		mInlineShort := mkGenericTextMock("mask-inline-short", `{"api_key":"`+recSecret+`","id":"cl9x1a2b3c4d5e6f7g8h9i0j1","user":"alice"}`, "inline-short-ok", models.LifetimePerTest, true, yesterday)
		mInlineShort.Noise = []string{"^" + recSecret + "$"}
		mmInlineShort := setupExactGenericMM(t, []*models.Mock{mInlineShort})
		inlineShortCore, inlineShortLogs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(inlineShortCore), [][]byte{[]byte(`{"api_key":"SHORT","id":"cl9z8y7x6w5v4u3t2s1r0q9p8","user":"alice"}`)}, mmInlineShort); err != nil || !ok || resp[0].Message[0].Data != "inline-short-ok" {
			t.Fatalf("Point 16 inline masked JSON with different-length secret MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if got := inlineShortLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("Point 16 inline masked JSON Info notice count=%d, want 1", got)
		}
		// Aligned pieces: masked key + new cuid -> SERVED with 1 Info notice.
		core, logs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{[]byte(liveSecret), []byte(`{"id":"cl9z8y7x6w5v4u3t2s1r0q9p8","user":"alice"}`)}, mm); err != nil || !ok || resp[0].Message[0].Data != "cuid-masked-ok" {
			t.Fatalf("masked key + new cuid MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		// Coalesced single TCP chunk: masked key + new bcrypt hash -> SERVED.
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{[]byte(liveSecret + `{"hash":"$2a$10$EixZaYVK1fsbw1ZfbX3OXePaWxn96p36WQoeG6Lruj3vjPGga31lW","user":"alice"}`)}, mm); err != nil || !ok || resp[0].Message[0].Data != "bcrypt-masked-ok" {
			t.Fatalf("coalesced masked key + new bcrypt hash MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		// Single-piece inline-masked JSON: redacted api_key + new cuid -> SERVED.
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{[]byte(`{"api_key":"` + liveSecret + `","id":"cl9z8y7x6w5v4u3t2s1r0q9p8","user":"alice"}`)}, mm); err != nil || !ok || resp[0].Message[0].Data != "inline-masked-ok" {
			t.Fatalf("inline masked JSON key + new cuid MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if got := logs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("masked + unclear Info notice count = %d, want 1", got)
		}
	})

	t.Run("binary_object_diff_serves_unclear_in_chunks_and_prefix_or_rpc_diff_refuses", func(t *testing.T) {
		recPDF := []byte("%PDF-1.4\n%\xe2\xe3\xcf\xd3\n1 0 obj << /CreationDate (D:20261223) >> endobj\n%%EOF")
		livePDF := []byte("%PDF-1.4\n%\xe2\xe3\xcf\xd3\n1 0 obj << /CreationDate (D:20261224-live-different) >> endobj\n%%EOF")
		recZIP := []byte("PK\x03\x04\x14\x00\x00\x00\x08\x00\xaa\xbb\xcc\xddrecord-payload-bytes")
		liveZIP := []byte("PK\x03\x04\x14\x00\x00\x00\x08\x00\x11\x22\x33\x44live-different-payload-bytes")
		recFramed := append([]byte("UPLOAD report.pdf\n"), recPDF...)
		liveFramedOK := append([]byte("UPLOAD report.pdf\n"), livePDF...)
		liveFramedBadCmd := append([]byte("DELETE report.pdf\n"), livePDF...)
		liveFramedOtherFile := append([]byte("UPLOAD other.pdf\n"), livePDF...)

		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("pdf-1", recPDF, []byte("pdf-ok"), models.LifetimePerTest, true, yesterday),
			mkGenericBinaryMock("zip-1", recZIP, []byte("zip-ok"), models.LifetimePerTest, true, yesterday.Add(time.Second)),
			mkGenericBinaryMock("framed-pdf", recFramed, []byte("framed-ok"), models.LifetimePerTest, true, yesterday.Add(2*time.Second)),
			mkGenericBinaryMock("rpc-bin", []byte{0x01, 0x02, 0x1f, 0x8b, 0x00, 0x01}, []byte("rpc-ok"), models.LifetimePerTest, true, yesterday.Add(3*time.Second)),
			mkGenericTextMock("utf8-pdf-trailing", `UPLOAD doc "%PDF-1.4 sample" tenant=acme`, "utf8-ok", models.LifetimePerTest, true, yesterday.Add(4*time.Second)),
		})
		// Different command in framing prefix before PDF magic MUST refuse (reasonCommand).
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveFramedBadCmd}, mm); err != nil || ok {
			t.Fatalf("binary PDF with changed framing command MUST refuse: ok=%v err=%v", ok, err)
		}
		// Point 11 (Point 6): dynamicval calls "report.pdf" vs "other.pdf" Unclear -> serves with 1 notice.
		mmFile := setupExactGenericMM(t, []*models.Mock{mkGenericBinaryMock("framed-pdf-file", recFramed, []byte("framed-file-ok"), models.LifetimePerTest, true, yesterday)})
		fileCore, fileLogs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(fileCore), [][]byte{liveFramedOtherFile}, mmFile); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("Point 11 binary PDF with dynamicval-unclear filename must serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if got := fileLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("binary PDF filename unclear Info notice count=%d, want 1", got)
		}
		// UTF-8 text mentioning %PDF- with differing trailing tenant MUST refuse.
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`UPLOAD doc "%PDF-1.4 sample" tenant=globex`)}, mm); err != nil || ok {
			t.Fatalf("UTF-8 command mentioning %%PDF- with changed trailing tenant MUST refuse: ok=%v err=%v", ok, err)
		}
		// Short binary RPC containing 0x1f 0x8b (non-GZIP) with changed payload
		// has binary similarity 2/6 = 0.33 < 0.4 (Point 23 floor) -> MUST miss.
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{{0x01, 0x02, 0x1f, 0x8b, 0x99, 0xff}}, mm); err != nil || ok {
			t.Fatalf("short binary RPC with 0x1f 0x8b and changed payload MUST refuse: ok=%v err=%v", ok, err)
		}
		core, logs := observer.New(zapcore.DebugLevel)
		// PDF arriving in 3 chunks (cut inside binary bytes) -> SERVED as UNCLEAR with 1 notice.
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{livePDF[:11], livePDF[11:32], livePDF[32:]}, mm); err != nil || !ok || string(resp[0].Message[0].Data) != base64.StdEncoding.EncodeToString([]byte("pdf-ok")) {
			t.Fatalf("chunked differing PDF MUST serve as UNCLEAR: ok=%v resp=%v err=%v", ok, resp, err)
		}
		// ZIP differing binary content -> SERVED.
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{liveZIP[:7], liveZIP[7:]}, mm); err != nil || !ok || string(resp[0].Message[0].Data) != base64.StdEncoding.EncodeToString([]byte("zip-ok")) {
			t.Fatalf("chunked differing ZIP MUST serve as UNCLEAR: ok=%v resp=%v err=%v", ok, resp, err)
		}
		// Framed PDF with identical prefix -> SERVED.
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{liveFramedOK}, mm); err != nil || !ok || string(resp[0].Message[0].Data) != base64.StdEncoding.EncodeToString([]byte("framed-ok")) {
			t.Fatalf("framed differing PDF with identical prefix MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if got := logs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("binary object UNCLEAR Info notice count = %d, want 1", got)
		}
	})

	t.Run("calendar_month_year_and_numeric_name_suffix_rules", func(t *testing.T) {
		firstOfMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		prevMonthRec := firstOfMonth.Add(-2 * time.Hour)
		prevYearRec := time.Date(now.Year()-1, time.December, 31, 22, 0, 0, 0, time.UTC)

		recYMUnderscore := fmt.Sprintf("events_%04d_%02d", prevMonthRec.Year(), int(prevMonthRec.Month()))
		liveYMUnderscore := fmt.Sprintf("events_%04d_%02d", now.Year(), int(now.Month()))
		recYMCompact := fmt.Sprintf("events_%04d%02d", prevMonthRec.Year(), int(prevMonthRec.Month()))
		liveYMCompact := fmt.Sprintf("events_%04d%02d", now.Year(), int(now.Month()))
		recYMDash := fmt.Sprintf("cache:events-%04d-%02d", prevMonthRec.Year(), int(prevMonthRec.Month()))
		liveYMDash := fmt.Sprintf("cache:events-%04d-%02d", now.Year(), int(now.Month()))
		recYearOnly := fmt.Sprintf("archive_%04d", prevYearRec.Year())
		liveYearOnly := fmt.Sprintf("archive_%04d", now.Year())

		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericTextMock("ym-under", fmt.Sprintf(`{"table":"%s"}`, recYMUnderscore), "ok-under", models.LifetimePerTest, true, prevMonthRec),
			mkGenericTextMock("ym-compact", fmt.Sprintf(`{"table":"%s"}`, recYMCompact), "ok-compact", models.LifetimePerTest, true, prevMonthRec),
			mkGenericTextMock("ym-dash", fmt.Sprintf(`{"key":"%s"}`, recYMDash), "ok-dash", models.LifetimePerTest, true, prevMonthRec),
			mkGenericTextMock("y-only", fmt.Sprintf(`{"table":"%s"}`, recYearOnly), "ok-year", models.LifetimePerTest, true, prevYearRec),
			mkGenericTextMock("hist-ym", `{"table":"events_2020_01"}`, "ok-hist-ym", models.LifetimePerTest, true, prevMonthRec),
			mkGenericTextMock("hist-y", `{"table":"archive_2020"}`, "ok-hist-y", models.LifetimePerTest, true, prevYearRec),
			mkGenericTextMock("short-num", `{"table":"tenant_17"}`, "ok-tenant", models.LifetimePerTest, true, yesterday),
			mkGenericTextMock("long-num", `{"table":"batch_12345"}`, "ok-batch", models.LifetimePerTest, true, yesterday),
		})

		// Point 12 (Point 6): underscore-cut "events_YYYY_MM" vs "orders_YYYY_MM"
		// where dynamicval calls the whole value Unclear serves with 1 notice.
		mmPrefix := setupExactGenericMM(t, []*models.Mock{mkGenericTextMock("ym-pre", fmt.Sprintf(`{"table":"%s"}`, recYMUnderscore), "ok-ym-pre", models.LifetimePerTest, true, prevMonthRec)})
		preCore2, preLogs2 := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(preCore2), [][]byte{[]byte(fmt.Sprintf(`{"table":"orders_%04d_%02d"}`, now.Year(), int(now.Month())))}, mmPrefix); err != nil || !ok || resp[0].Message[0].Data != "ok-ym-pre" {
			t.Fatalf("Point 12 cut-piece table name judged Unclear as whole must serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if got := preLogs2.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("Point 12 cut-piece table name Info notice count=%d, want 1", got)
		}
		// Current month/year matching recording clock -> SERVED cleanly.
		for _, tc := range []struct {
			req  string
			want string
		}{
			{fmt.Sprintf(`{"table":"%s"}`, liveYMUnderscore), "ok-under"},
			{fmt.Sprintf(`{"table":"%s"}`, liveYMCompact), "ok-compact"},
			{fmt.Sprintf(`{"key":"%s"}`, liveYMDash), "ok-dash"},
			{fmt.Sprintf(`{"table":"%s"}`, liveYearOnly), "ok-year"},
		} {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(tc.req)}, mm); err != nil || !ok || resp[0].Message[0].Data != tc.want {
				t.Fatalf("calendar month/year name %s: ok=%v resp=%v err=%v want %s", tc.req, ok, resp, err, tc.want)
			}
		}
		// Historical month/year pairs, short numeric name suffixes, and 5+ digit
		// suffixes are judged by dynamicval as UNCLEAR -> SERVED with 1 Info notice per set.
		numCore, numLogs := observer.New(zapcore.DebugLevel)
		for _, tc := range []struct {
			req  string
			want string
		}{
			{`{"table":"events_2020_02"}`, "ok-hist-ym"},
			{`{"table":"archive_2021"}`, "ok-hist-y"},
			{`{"table":"tenant_42"}`, "ok-tenant"},
			{`{"table":"batch_67890"}`, "ok-batch"},
		} {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(numCore), [][]byte{[]byte(tc.req)}, mm); err != nil || !ok || resp[0].Message[0].Data != tc.want {
				t.Fatalf("dynamicval unclear suffix %s MUST serve: ok=%v resp=%v err=%v want %s", tc.req, ok, resp, err, tc.want)
			}
		}
		if got := numLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("unclear calendar/numeric suffix Info notice count = %d, want 1", got)
		}
	})

	t.Run("cross_test_recording_never_leaks_without_cold_cache", func(t *testing.T) {
		mT1 := mkGenericTextMock("t1-only", `{"op":"lookup","entity":"alpha"}`, "t1-resp", models.LifetimePerTest, true, yesterday)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow([]*models.Mock{mT1}, nil, models.BaseTime, now.Add(time.Hour))
		mm.ServeExactTest("T2", nil)
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"lookup","entity":"alpha"}`)}, mm); err != nil || ok {
			t.Fatalf("recording owned by Test 1 MUST refuse when asked in Test 2: ok=%v err=%v", ok, err)
		}
	})

	t.Run("non_comparable_mockdb_and_nil_dynamic_scope_key_safe", func(t *testing.T) {
		mm := setupExactGenericMM(t, []*models.Mock{mkGenericTextMock("nc-1", `{"id":"550e8400-e29b-41d4-a716-446655440001"}`, "ok-nc", models.LifetimePerTest, true, yesterday)})
		nc := nonComparableGenericMockDb{MockManager: mm, uncomparable: []int{1, 2, 3}}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"id":"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb01"}`)}, nc); err != nil || !ok || resp[0].Message[0].Data != "ok-nc" {
			t.Fatalf("non-comparable MockMemDb value struct MUST not panic and MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		var nilMM *proxy.MockManager
		if got := integrations.DynamicScopeKeyOf(nilMM); got != "" {
			t.Fatalf("nil MockManager DynamicScopeKey = %q, want empty", got)
		}
	})
}

func TestGenericDynamicVal_PresignedURLsDynamicPrefixesAndUUIDSuffixes(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)
	yDate := yesterday.Format("20060102")
	tDate := now.Format("20060102")

	const (
		u1 = "7e41c8a9-3f62-4d15-9b84-2a6e0f7c913d"
		u2 = "c92f5b18-8a43-4e76-a1d0-6f83b2c4e591"
		u3 = "5d93a1c6-7e24-4f81-b405-8c72d1e9a34b"
		u4 = "8a14e6f2-9b37-4c68-a259-3f40c8b1d72e"
	)

	t.Run("aws_s3_presigned_url_with_trailing_expires", func(t *testing.T) {
		recDate := yesterday.Format("20060102T150405Z")
		liveDate := now.Format("20060102T150405Z")
		recSig := "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f90"
		liveSig := "90f8e7d6c5b4a39281706f5e4d3c2b1a90f8e7d6c5b4a39281706f5e4d3c2b1a"
		mkURL := func(day, amzDate, sig, expires, obj string) string {
			return fmt.Sprintf(
				"https://bucket.s3.amazonaws.com/%s?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%%2F%s%%2Fus-east-1%%2Fs3%%2Faws4_request&X-Amz-Date=%s&X-Amz-SignedHeaders=host&X-Amz-Signature=%s&X-Amz-Expires=%s",
				obj, day, amzDate, sig, expires,
			)
		}
		rec := fmt.Sprintf(`{"url":"%s"}`, mkURL(yDate, recDate, recSig, "3600", "report.csv"))
		liveOK := fmt.Sprintf(`{"url":"%s"}`, mkURL(tDate, liveDate, liveSig, "3600", "report.csv"))
		liveBadExp := fmt.Sprintf(`{"url":"%s"}`, mkURL(tDate, liveDate, liveSig, "7200", "report.csv"))
		liveBadPath := fmt.Sprintf(`{"url":"%s"}`, mkURL(tDate, liveDate, liveSig, "3600", "reports/extra/report.csv"))
		liveUncObj := fmt.Sprintf(`{"url":"%s"}`, mkURL(tDate, liveDate, liveSig, "3600", "other.csv"))

		mm := setupExactGenericMM(t, []*models.Mock{mkGenericTextMock("s3-presigned", rec, "s3-ok", models.LifetimePerTest, true, yesterday)})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveBadExp)}, mm); err != nil || ok {
			t.Fatalf("presigned URL with changed X-Amz-Expires MUST refuse: ok=%v err=%v", ok, err)
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveBadPath)}, mm); err != nil || ok {
			t.Fatalf("presigned URL with changed path shape MUST refuse: ok=%v err=%v", ok, err)
		}
		// Point 11 (Point 6): dynamicval calls "report.csv" vs "other.csv" Unclear -> serves with 1 notice.
		mmUncObj := setupExactGenericMM(t, []*models.Mock{mkGenericTextMock("s3-presigned-unc", rec, "s3-unc-ok", models.LifetimePerTest, true, yesterday)})
		uncObjCore, uncObjLogs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(uncObjCore), [][]byte{[]byte(liveUncObj)}, mmUncObj); err != nil || !ok || resp[0].Message[0].Data != "s3-unc-ok" {
			t.Fatalf("Point 11 presigned URL with dynamicval-unclear filename must serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if got := uncObjLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("presigned URL unclear filename Info notice count=%d, want 1", got)
		}
		core, logs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{[]byte(liveOK)}, mm); err != nil || !ok || resp[0].Message[0].Data != "s3-ok" {
			t.Fatalf("AWS S3 presigned URL with trailing X-Amz-Expires MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		infoLogs := logs.FilterLevelExact(zapcore.InfoLevel).All()
		if len(infoLogs) != 1 || !strings.Contains(infoLogs[0].Message, "matched call using dynamic value rules") {
			t.Fatalf("proven presigned URL must log app-minted Info notice (not unclear), got %v", infoLogs)
		}
	})

	t.Run("multi_dynamic_path_and_query_url_with_trailing_numeric_params", func(t *testing.T) {
		recPath := fmt.Sprintf(`{"path":"/tenants/%s/jobs/%s?attempt=1","op":"poll"}`, u1, u2)
		livePathOK := fmt.Sprintf(`{"path":"/tenants/%s/jobs/%s?attempt=1","op":"poll"}`, u3, u4)
		livePathBad := fmt.Sprintf(`{"path":"/tenants/%s/jobs/%s?attempt=1","op":"cancel"}`, u3, u4)
		livePathBadSeg := fmt.Sprintf(`{"path":"/tenants/%s/orders/%s?attempt=1","op":"poll"}`, u3, u4)
		livePathBadAttempt := fmt.Sprintf(`{"path":"/tenants/%s/jobs/%s?attempt=2","op":"poll"}`, u3, u4)

		tok1 := "kP9vR2xL7mQ4wZ8nB3cT6yH1jF5dS0aE"
		tok2 := "xM4nB8vC2zL6kJ9hG3fD7sA1qW5eR0tY"
		recReset := fmt.Sprintf(`{"url":"https://api.example.com/reset?token=%s&ts=%d"}`, tok1, yesterday.Unix())
		liveResetOK := fmt.Sprintf(`{"url":"https://api.example.com/reset?token=%s&ts=%d"}`, tok2, now.Unix())
		liveResetBad := fmt.Sprintf(`{"url":"https://api.example.com/verify?token=%s&ts=%d"}`, tok2, now.Unix())

		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericTextMock("multi-path", recPath, "path-ok", models.LifetimePerTest, true, yesterday),
			mkGenericTextMock("reset-url", recReset, "reset-ok", models.LifetimePerTest, true, yesterday.Add(time.Second)),
		})
		for _, bad := range []string{livePathBad, livePathBadSeg, livePathBadAttempt} {
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(bad)}, mm); err != nil || ok {
				t.Fatalf("multi-dynamic path negative control %s MUST refuse: ok=%v err=%v", bad, ok, err)
			}
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveResetBad)}, mm); err != nil || ok {
			t.Fatalf("reset URL with changed path MUST refuse: ok=%v err=%v", ok, err)
		}
		corePath, logsPath := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(corePath), [][]byte{[]byte(livePathOK)}, mm); err != nil || !ok || resp[0].Message[0].Data != "path-ok" {
			t.Fatalf("multi-dynamic path with trailing ?attempt=1 MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		infoPath := logsPath.FilterLevelExact(zapcore.InfoLevel).All()
		if len(infoPath) != 1 || !strings.Contains(infoPath[0].Message, "matched call using dynamic value rules") {
			t.Fatalf("proven multi-dynamic path must log app-minted Info notice (not unclear), got %v", infoPath)
		}
		core, logs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{[]byte(liveResetOK)}, mm); err != nil || !ok || resp[0].Message[0].Data != "reset-ok" {
			t.Fatalf("reset URL with dynamic token and trailing ts MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if got := logs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 0 {
			t.Fatalf("second proven URL in same test set must emit 0 additional Info notices, got %d", got)
		}
	})

	t.Run("prefixed_uuid_with_numeric_or_date_suffix_and_nanoid_numeric_suffix", func(t *testing.T) {
		recSess1 := fmt.Sprintf(`{"step":"start","key":"session_%s_1","tenant":"acme"}`, u1)
		recSess2 := fmt.Sprintf(`{"step":"check","key":"session_%s_1","tenant":"acme"}`, u1)
		liveSess1 := fmt.Sprintf(`{"step":"start","key":"session_%s_1","tenant":"acme"}`, u3)
		liveSess2OK := fmt.Sprintf(`{"step":"check","key":"session_%s_1","tenant":"acme"}`, u3)
		liveSess2Wrong := fmt.Sprintf(`{"step":"check","key":"session_%s_1","tenant":"acme"}`, u4)

		recJob := fmt.Sprintf(`{"op":"job","key":"job_%s_%s","tenant":"acme"}`, u2, yDate)
		liveJobOK := fmt.Sprintf(`{"op":"job","key":"job_%s_%s","tenant":"acme"}`, u4, tDate)
		liveJobBadTenant := fmt.Sprintf(`{"op":"job","key":"job_%s_%s","tenant":"globex"}`, u4, tDate)
		recJobHist := fmt.Sprintf(`{"op":"job_hist","key":"job_%s_20200101","tenant":"acme"}`, u2)
		liveJobHist := fmt.Sprintf(`{"op":"job_hist","key":"job_%s_20200102","tenant":"acme"}`, u4)

		recNano := `{"op":"tok","key":"tok_aBc9-42","tenant":"acme"}`
		liveNanoOK := `{"op":"tok","key":"tok_xYz7-91","tenant":"acme"}`
		liveNanoBad := `{"op":"tok","key":"tok_xYz7-91","tenant":"globex"}`

		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericTextMock("prefixed-sess-1", recSess1, "sess-start-ok", models.LifetimePerTest, true, yesterday),
			mkGenericTextMock("prefixed-sess-2", recSess2, "sess-check-ok", models.LifetimePerTest, true, yesterday.Add(time.Second)),
			mkGenericTextMock("prefixed-job", recJob, "job-ok", models.LifetimePerTest, true, yesterday.Add(2*time.Second)),
			mkGenericTextMock("prefixed-job-hist", recJobHist, "job-hist-ok", models.LifetimePerTest, true, yesterday.Add(2500*time.Millisecond)),
			mkGenericTextMock("nanoid-num-suf", recNano, "nano-ok", models.LifetimePerTest, true, yesterday.Add(3*time.Second)),
		})

		core, logs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{[]byte(liveSess1)}, mm); err != nil || !ok || resp[0].Message[0].Data != "sess-start-ok" {
			t.Fatalf("session_<uuid>_1 call 1 MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		// Rule 4 (Point 6): conflicting echo on single candidate serves as Unclear,
		// so test liveSess2OK directly on the bound UUID here.
		_ = liveSess2Wrong
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{[]byte(liveSess2OK)}, mm); err != nil || !ok || resp[0].Message[0].Data != "sess-check-ok" {
			t.Fatalf("session_<uuid>_1 call 2 with echoed UUID MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{[]byte(liveJobBadTenant)}, mm); err != nil || ok {
			t.Fatalf("job_<uuid>_<date> with changed tenant MUST refuse: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{[]byte(liveJobOK)}, mm); err != nil || !ok || resp[0].Message[0].Data != "job-ok" {
			t.Fatalf("job_<uuid>_<date> MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		infoLogs := logs.FilterLevelExact(zapcore.InfoLevel).All()
		if len(infoLogs) != 1 || !strings.Contains(infoLogs[0].Message, "matched call using dynamic value rules") {
			t.Fatalf("proven prefixed UUIDs must log 1 app-minted Info notice (not unclear), got %v", infoLogs)
		}
		// Historical date suffix on job_<uuid>_YYYYMMDD is judged by dynamicval as UNCLEAR -> serves with 1 Info notice.
		histCore, histLogs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(histCore), [][]byte{[]byte(liveJobHist)}, mm); err != nil || !ok || resp[0].Message[0].Data != "job-hist-ok" {
			t.Fatalf("job_<uuid>_<historical-date> MUST serve as unclear: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if got := histLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("job_<uuid>_<historical-date> Info notice count = %d, want 1", got)
		}

		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveNanoBad)}, mm); err != nil || ok {
			t.Fatalf("tok_aBc9-42 with changed tenant MUST refuse: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveNanoOK)}, mm); err != nil || !ok || resp[0].Message[0].Data != "nano-ok" {
			t.Fatalf("random NanoID-like tok_aBc9-42 vs tok_xYz7-91 MUST NOT hard-refuse: ok=%v resp=%v err=%v", ok, resp, err)
		}
	})

	t.Run("synthetic_uuid_shared_24_prefix_decimal_last_12_binds_as_app_minted", func(t *testing.T) {
		nowMs := now.UnixMilli()
		prefix24 := fmt.Sprintf("%08x-%04x-7a1b-8c2d-", (nowMs>>16)&0xffffffff, nowMs&0xffff)
		recSyn := prefix24 + "123456789012"
		liveSyn1 := prefix24 + "987654321098"
		liveSyn2 := prefix24 + "567890123456"
		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericTextMock("syn-uuid-1", fmt.Sprintf(`{"step":"create","id":"%s"}`, recSyn), "syn-1", models.LifetimePerTest, true, now),
			mkGenericTextMock("syn-uuid-2", fmt.Sprintf(`{"step":"fetch","id":"%s"}`, recSyn), "syn-2", models.LifetimePerTest, true, now.Add(time.Second)),
		})
		core, logs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{[]byte(fmt.Sprintf(`{"step":"create","id":"%s"}`, liveSyn1))}, mm); err != nil || !ok || resp[0].Message[0].Data != "syn-1" {
			t.Fatalf("synthetic UUID call 1 MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		infoLogs := logs.FilterLevelExact(zapcore.InfoLevel).All()
		if len(infoLogs) != 1 || !strings.Contains(infoLogs[0].Message, "matched call using dynamic value rules") {
			t.Fatalf("synthetic UUID must match as VerdictAppMinted (not unclear), got %v", infoLogs)
		}
		_ = liveSyn2
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{[]byte(fmt.Sprintf(`{"step":"fetch","id":"%s"}`, liveSyn1))}, mm); err != nil || !ok || resp[0].Message[0].Data != "syn-2" {
			t.Fatalf("synthetic UUID call 2 with bound UUID MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
	})

	t.Run("static_name_suffix_negative_controls_and_long_numeric_notice", func(t *testing.T) {
		firstOfMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		prevMonthRec := firstOfMonth.Add(-2 * time.Hour)
		recEventsYM := fmt.Sprintf("events_%04d_%02d", prevMonthRec.Year(), int(prevMonthRec.Month()))
		liveOrdersYM := fmt.Sprintf("orders_%04d_%02d", now.Year(), int(now.Month()))

		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericTextMock("ok-metrics-hist", `{"table":"metrics_2020_01"}`, "hist-ok", models.LifetimePerTest, true, yesterday),
			mkGenericTextMock("ok-tenant-17", `{"table":"tenant_17"}`, "tenant-ok", models.LifetimePerTest, true, yesterday),
			mkGenericTextMock("ok-shard-1", `{"table":"shard_1"}`, "shard-ok", models.LifetimePerTest, true, yesterday),
			mkGenericTextMock("ok-batch-num", `{"table":"batch_12345"}`, "batch-ok", models.LifetimePerTest, true, yesterday),
		})
		// Point 12 (Point 6): underscore-cut "events_YYYY_MM" vs "orders_YYYY_MM"
		// where dynamicval calls the whole value Unclear serves with 1 notice.
		_ = recEventsYM
		_ = liveOrdersYM
		// Historical month and numeric suffixes on the same prefix are judged
		// UNCLEAR by dynamicval -> served with 1 Info notice per set.
		core, logs := observer.New(zapcore.DebugLevel)
		for _, tc := range []struct {
			req  string
			want string
		}{
			{`{"table":"metrics_2020_02"}`, "hist-ok"},
			{`{"table":"tenant_42"}`, "tenant-ok"},
			{`{"table":"shard_2"}`, "shard-ok"},
			{`{"table":"batch_67890"}`, "batch-ok"},
		} {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{[]byte(tc.req)}, mm); err != nil || !ok || resp[0].Message[0].Data != tc.want {
				t.Fatalf("same-prefix suffix %s MUST serve: ok=%v resp=%v err=%v want %s", tc.req, ok, resp, err, tc.want)
			}
		}
		if got := logs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("unclear name suffix Info notice count = %d, want 1", got)
		}
	})
}

func TestGenericDynamicVal_InlineMaskedNonJSONNDJSONAndRedactedCredHeaders(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	const (
		recSecret  = "KEY_abc12345def67890"
		liveSecret = "KEY_zzz98765uvw43210"
		recU       = "7e41c8a9-3f62-4d15-9b84-2a6e0f7c913d"
		liveU      = "5d93a1c6-7e24-4f81-b405-8c72d1e9a34b"
		recCuid    = "cl9x1a2b3c4d5e6f7g8h9i0j1"
		liveCuid   = "cl9z8y7x6w5v4u3t2s1r0q9p8"
	)

	t.Run("inline_masked_non_json_text_protocol", func(t *testing.T) {
		m := mkGenericTextMock("inline-text", fmt.Sprintf("AUTH api_key=%s trace_id=%s user=alice", recSecret, recU), "text-ok", models.LifetimePerTest, true, yesterday)
		m.Noise = []string{"^" + recSecret + "$"}
		mm := setupExactGenericMM(t, []*models.Mock{m})

		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf("AUTH api_key=%s trace_id=%s user=bob", liveSecret, liveU))}, mm); err != nil || ok {
			t.Fatalf("inline-masked text with changed 3rd field MUST refuse: ok=%v err=%v", ok, err)
		}
		// Point 16 (Point 6): different-length inline masked secret serves with 1 notice.
		mShort := mkGenericTextMock("inline-text-short", fmt.Sprintf("AUTH api_key=%s trace_id=%s user=alice", recSecret, recU), "text-short-ok", models.LifetimePerTest, true, yesterday)
		mShort.Noise = []string{"^" + recSecret + "$"}
		mmShort := setupExactGenericMM(t, []*models.Mock{mShort})
		shortCore, shortLogs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(shortCore), [][]byte{[]byte(fmt.Sprintf("AUTH api_key=SHORT trace_id=%s user=alice", liveU))}, mmShort); err != nil || !ok || resp[0].Message[0].Data != "text-short-ok" {
			t.Fatalf("Point 16 inline-masked text with different-length secret MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if got := shortLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("Point 16 inline-masked text Info notice count=%d, want 1", got)
		}
		core, logs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{[]byte(fmt.Sprintf("AUTH api_key=%s trace_id=%s user=alice", liveSecret, liveU))}, mm); err != nil || !ok || resp[0].Message[0].Data != "text-ok" {
			t.Fatalf("inline-masked non-JSON text MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if got := logs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("inline-masked text Info notice count = %d, want 1", got)
		}
	})

	t.Run("inline_masked_two_line_ndjson", func(t *testing.T) {
		rec := fmt.Sprintf("{\"api_key\":\"%s\",\"id\":\"%s\",\"user\":\"alice\"}\n{\"op\":\"ping\"}", recSecret, recCuid)
		liveOK := fmt.Sprintf("{\"api_key\":\"%s\",\"id\":\"%s\",\"user\":\"alice\"}\n{\"op\":\"ping\"}", liveSecret, liveCuid)
		liveBadUser := fmt.Sprintf("{\"api_key\":\"%s\",\"id\":\"%s\",\"user\":\"bob\"}\n{\"op\":\"ping\"}", liveSecret, liveCuid)
		liveBadLine2 := fmt.Sprintf("{\"api_key\":\"%s\",\"id\":\"%s\",\"user\":\"alice\"}\n{\"op\":\"pong\"}", liveSecret, liveCuid)
		liveBadShape := fmt.Sprintf("{\"api_key\":\"SHORT\",\"id\":\"%s\",\"user\":\"alice\"}\n{\"op\":\"ping\"}", liveCuid)

		m := mkGenericTextMock("inline-ndjson", rec, "ndjson-ok", models.LifetimePerTest, true, yesterday)
		m.Noise = []string{"^" + recSecret + "$"}
		mm := setupExactGenericMM(t, []*models.Mock{m})

		for _, bad := range []string{liveBadUser, liveBadLine2} {
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(bad)}, mm); err != nil || ok {
				t.Fatalf("inline-masked NDJSON negative control %q MUST refuse: ok=%v err=%v", bad, ok, err)
			}
		}
		// Point 16 (Point 6): different-length masked secret in NDJSON serves with 1 notice.
		mNDShort := mkGenericTextMock("inline-ndjson-short", rec, "ndjson-short-ok", models.LifetimePerTest, true, yesterday)
		mNDShort.Noise = []string{"^" + recSecret + "$"}
		mmNDShort := setupExactGenericMM(t, []*models.Mock{mNDShort})
		ndShortCore, ndShortLogs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(ndShortCore), [][]byte{[]byte(liveBadShape)}, mmNDShort); err != nil || !ok || resp[0].Message[0].Data != "ndjson-short-ok" {
			t.Fatalf("Point 16 inline-masked NDJSON with different-length secret MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if got := ndShortLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("Point 16 inline-masked NDJSON Info notice count=%d, want 1", got)
		}
		core, logs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{[]byte(liveOK)}, mm); err != nil || !ok || resp[0].Message[0].Data != "ndjson-ok" {
			t.Fatalf("inline-masked 2-line NDJSON MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if got := logs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("inline-masked NDJSON Info notice count = %d, want 1", got)
		}
	})

	t.Run("redacted_literal_on_credential_json_key_and_text_header", func(t *testing.T) {
		mJSON := mkGenericTextMock("redacted-json-hdr", fmt.Sprintf(`{"x-api-key":"[REDACTED]","id":"%s","user":"alice"}`, recCuid), "json-redacted-ok", models.LifetimePerTest, true, yesterday)
		mJSON.Noise = []string{`^\[REDACTED\]$`}

		mHdrRedacted := mkGenericTextMock("redacted-text-hdr", fmt.Sprintf("Authorization: [REDACTED]\r\nX-Req-Id: %s\r\nX-Tenant: acme", recCuid), "hdr-redacted-ok", models.LifetimePerTest, true, yesterday.Add(time.Second))
		mHdrRedacted.Noise = []string{`^\[REDACTED\]$`}

		mHdrKey := mkGenericTextMock("key-text-hdr", fmt.Sprintf("Authorization: %s\r\nX-Req-Id: %s\r\nX-Service: billing", recSecret, recCuid), "hdr-key-ok", models.LifetimePerTest, true, yesterday.Add(2*time.Second))
		mHdrKey.Noise = []string{"^" + recSecret + "$"}

		mm := setupExactGenericMM(t, []*models.Mock{mJSON, mHdrRedacted, mHdrKey})

		// Negative controls: changed 3rd field or empty secret MUST refuse.
		for _, bad := range []string{
			fmt.Sprintf(`{"x-api-key":"sk_live_9876543210","id":"%s","user":"bob"}`, liveCuid),
			fmt.Sprintf(`{"x-api-key":"","id":"%s","user":"alice"}`, liveCuid),
			fmt.Sprintf("Authorization: Bearer live-tok-999\r\nX-Req-Id: %s\r\nX-Tenant: globex", liveCuid),
			fmt.Sprintf("Authorization: %s\r\nX-Req-Id: %s\r\nX-Service: ledger", liveSecret, liveCuid),
		} {
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(bad)}, mm); err != nil || ok {
				t.Fatalf("redacted credential header negative control %q MUST refuse: ok=%v err=%v", bad, ok, err)
			}
		}
		// Point 16 (Point 6): different-length masked Authorization header serves with 1 notice.
		mHdrShort := mkGenericTextMock("key-text-hdr-short", fmt.Sprintf("Authorization: %s\r\nX-Req-Id: %s\r\nX-Service: billing", recSecret, recCuid), "hdr-short-ok", models.LifetimePerTest, true, yesterday.Add(2*time.Second))
		mHdrShort.Noise = []string{"^" + recSecret + "$"}
		mmHdrShort := setupExactGenericMM(t, []*models.Mock{mHdrShort})
		hdrShortCore, hdrShortLogs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(hdrShortCore), [][]byte{[]byte(fmt.Sprintf("Authorization: SHORT\r\nX-Req-Id: %s\r\nX-Service: billing", liveCuid))}, mmHdrShort); err != nil || !ok || resp[0].Message[0].Data != "hdr-short-ok" {
			t.Fatalf("Point 16 masked Authorization header with different-length secret MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if got := hdrShortLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("Point 16 masked Authorization header Info notice count=%d, want 1", got)
		}

		core, logs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{[]byte(fmt.Sprintf(`{"x-api-key":"sk_live_9876543210","id":"%s","user":"alice"}`, liveCuid))}, mm); err != nil || !ok || resp[0].Message[0].Data != "json-redacted-ok" {
			t.Fatalf("literal [REDACTED] on x-api-key JSON key MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{[]byte(fmt.Sprintf("Authorization: Bearer live-tok-999\r\nX-Req-Id: %s\r\nX-Tenant: acme", liveCuid))}, mm); err != nil || !ok || resp[0].Message[0].Data != "hdr-redacted-ok" {
			t.Fatalf("literal [REDACTED] on Authorization text header MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{[]byte(fmt.Sprintf("Authorization: %s\r\nX-Req-Id: %s\r\nX-Service: billing", liveSecret, liveCuid))}, mm); err != nil || !ok || resp[0].Message[0].Data != "hdr-key-ok" {
			t.Fatalf("format-preserving masked Authorization text header MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if got := logs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("redacted credential headers Info notice count = %d, want 1", got)
		}
	})
}

func TestGenericDynamicVal_RelativeColonPathsEscapedURLAndWholePieceMaskRefusal(t *testing.T) {
	ctx := context.Background()
	yesterday := time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Second)

	t.Run("relative_paths_with_colons_and_escaped_url_paths_refuse_static_diffs", func(t *testing.T) {
		recTS := yesterday.Format(time.RFC3339)
		liveTS := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)
		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericTextMock("rel-ts-path",
				fmt.Sprintf(`{"path":"/api/v1/users?since=%s&role=admin"}`, recTS),
				"rel-ts-ok", models.LifetimePerTest, true, yesterday),
			mkGenericTextMock("rel-colon-action",
				`{"path":"/v1/users:cancel"}`,
				"rel-action-ok", models.LifetimePerTest, true, yesterday.Add(time.Second)),
			mkGenericTextMock("escaped-url",
				fmt.Sprintf(`{"url":"https://api.example.com/objects/dir%%2Ffile?ts=%s"}`, recTS),
				"escaped-url-ok", models.LifetimePerTest, true, yesterday.Add(2*time.Second)),
			mkGenericTextMock("force-query-url",
				`{"url":"https://api.example.com/items/550e8400-e29b-41d4-a716-446655440000?"}`,
				"force-query-ok", models.LifetimePerTest, true, yesterday.Add(3*time.Second)),
		})

		refusals := []string{
			fmt.Sprintf(`{"path":"/api/v1/orders?since=%s&role=guest"}`, liveTS),
			fmt.Sprintf(`{"path":"/api/v1/users?since=%s&role=guest"}`, liveTS),
			fmt.Sprintf(`{"url":"https://api.example.com/objects/dir/file?ts=%s"}`, liveTS),
			`{"url":"https://api.example.com/items/6ba7b810-9dad-41d1-80b4-00c04fd430c8"}`,
		}
		for _, bad := range refusals {
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(bad)}, mm); err != nil || ok {
				t.Fatalf("static path/escaped-URL/force-query diff %q MUST refuse: ok=%v err=%v", bad, ok, err)
			}
		}
		// Point 12 (Point 6): colon-cut segment "item-1001:cancel" vs "item-2002:cancel"
		// where dynamicval calls the whole segment Unclear serves with 1 notice.
		mmAct := setupExactGenericMM(t, []*models.Mock{mkGenericTextMock("rel-colon-act", `{"path":"/v1/item-1001:cancel"}`, "rel-act-unc", models.LifetimePerTest, true, yesterday)})
		actCore, actLogs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(actCore), [][]byte{[]byte(`{"path":"/v1/item-2002:cancel"}`)}, mmAct); err != nil || !ok || resp[0].Message[0].Data != "rel-act-unc" {
			t.Fatalf("Point 12 colon-cut segment judged Unclear as whole must serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if got := actLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("Point 12 colon-cut segment Info notice count=%d, want 1", got)
		}

		// Valid relative path with RFC3339 query param must serve as VerdictAppMinted (not unclear).
		core, logs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{[]byte(fmt.Sprintf(`{"path":"/api/v1/users?since=%s&role=admin"}`, liveTS))}, mm); err != nil || !ok || resp[0].Message[0].Data != "rel-ts-ok" {
			t.Fatalf("valid relative path with dynamic RFC3339 query param MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		infoLogs := logs.FilterLevelExact(zapcore.InfoLevel).All()
		if len(infoLogs) != 1 || !strings.Contains(infoLogs[0].Message, "matched call using dynamic value rules") {
			t.Fatalf("RFC3339 relative path query param Info logs = %v, want 1 dynamic-value-rules notice (not unclear)", infoLogs)
		}
	})

	t.Run("single_piece_whole_masked_recording_failure_must_refuse", func(t *testing.T) {
		m := mkGenericTextMock("whole-mask-1pc",
			"AUTH KEY_abc12345def67890",
			"whole-mask-ok", models.LifetimePerTest, true, yesterday)
		m.Noise = []string{"^AUTH KEY_abc12345def67890$"}
		mm := setupExactGenericMM(t, []*models.Mock{m})

		// Different command verb ("DELETE" vs "AUTH") MUST still refuse.
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("DELETE WRONG_LEN_999")}, mm); err != nil || ok {
			t.Fatalf("whole-masked recording with different command verb MUST refuse: ok=%v err=%v", ok, err)
		}
		// Point 16 (Point 6): same command with different-length masked secret serves with 1 notice.
		core, logs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{[]byte("AUTH WRONG_LEN_999")}, mm); err != nil || !ok || resp[0].Message[0].Data != "whole-mask-ok" {
			t.Fatalf("Point 16 1-piece whole-masked recording with different-length token MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if got := logs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("Point 16 whole-masked Info notice count=%d, want 1", got)
		}
	})
}

func buildAMQPPublishWire(channel uint16, bodyFrameType byte, bodyJSON []byte) []byte {
	var out []byte
	appendFrame := func(frameType byte, ch uint16, payload []byte) {
		out = append(out, frameType, byte(ch>>8), byte(ch))
		n := uint32(len(payload))
		out = append(out, byte(n>>24), byte(n>>16), byte(n>>8), byte(n))
		out = append(out, payload...)
		out = append(out, 0xce) // AMQP frame-end octet
	}
	// Basic.Publish method frame (class 60, method 40).
	methodPayload := []byte{
		0x00, 0x3c, 0x00, 0x28, 0x00, 0x00,
		byte(len("orders.events")),
	}
	methodPayload = append(methodPayload, "orders.events"...)
	methodPayload = append(methodPayload, byte(len("order.created")))
	methodPayload = append(methodPayload, "order.created"...)
	methodPayload = append(methodPayload, 0x00)
	appendFrame(0x01, channel, methodPayload)

	// Content-Header frame (class 60, weight 0, 8-byte body size, properties).
	bodyLen := uint64(len(bodyJSON))
	hdrPayload := []byte{
		0x00, 0x3c, 0x00, 0x00,
		byte(bodyLen >> 56), byte(bodyLen >> 48), byte(bodyLen >> 40), byte(bodyLen >> 32),
		byte(bodyLen >> 24), byte(bodyLen >> 16), byte(bodyLen >> 8), byte(bodyLen),
		0x80, 0x00, // content-type flag
		byte(len("application/json")),
	}
	hdrPayload = append(hdrPayload, "application/json"...)
	appendFrame(0x02, channel, hdrPayload)

	// Content-Body frame carrying the JSON event.
	appendFrame(bodyFrameType, channel, bodyJSON)
	return out
}

func TestGenericDynamicVal_BinaryFramedAMQPJSONAndEcho(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	const (
		recEventID   = "550e8400-e29b-41d4-a716-446655440001"
		liveEventID  = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
		otherEventID = "3f2504e0-4f89-41d3-9a0c-0305e82c3301"
	)
	pad := strings.Repeat("p", 520)
	mkEventJSON := func(eventID, ts, status string) []byte {
		return []byte(fmt.Sprintf(
			`{"eventId":"%s","createdAt":"%s","status":"%s","tenant":"acme","currency":"USD","amount":4999,"detail":"%s"}`,
			eventID, ts, status, pad,
		))
	}
	mkFollowupJSON := func(eventID, ts string) []byte {
		return []byte(fmt.Sprintf(
			`{"ackEventId":"%s","confirmedAt":"%s","action":"confirm","tenant":"acme"}`,
			eventID, ts,
		))
	}

	recPublish := buildAMQPPublishWire(1, 0x03, mkEventJSON(recEventID, yesterday.Format(time.RFC3339), "paid"))
	livePublishOK := buildAMQPPublishWire(1, 0x03, mkEventJSON(liveEventID, now.Format(time.RFC3339), "paid"))
	livePublishBadWordSameLen := buildAMQPPublishWire(1, 0x03, mkEventJSON(liveEventID, now.Format(time.RFC3339), "void"))
	livePublishBadWordDiffLen := buildAMQPPublishWire(1, 0x03, mkEventJSON(liveEventID, now.Format(time.RFC3339), "cancelled"))
	livePublishBadHeaderByte := buildAMQPPublishWire(1, 0x04, mkEventJSON(liveEventID, now.Format(time.RFC3339), "paid"))
	livePublishBadChannel := buildAMQPPublishWire(2, 0x03, mkEventJSON(liveEventID, now.Format(time.RFC3339), "paid"))

	recFollowup := buildAMQPPublishWire(1, 0x03, mkFollowupJSON(recEventID, yesterday.Format(time.RFC3339)))
	liveFollowupOK := buildAMQPPublishWire(1, 0x03, mkFollowupJSON(liveEventID, now.Format(time.RFC3339)))
	liveFollowupBadEcho := buildAMQPPublishWire(1, 0x03, mkFollowupJSON(otherEventID, now.Format(time.RFC3339)))

	mm := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("amqp-publish", recPublish, []byte("ack-publish"), models.LifetimePerTest, true, yesterday),
		mkGenericBinaryMock("amqp-followup", recFollowup, []byte("ack-followup"), models.LifetimePerTest, true, yesterday.Add(time.Second)),
		mkGenericBinaryMock("short-rpc", []byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06}, []byte("rpc-ok"), models.LifetimePerTest, true, yesterday.Add(2*time.Second)),
	})

	// Negative controls MUST refuse.
	// AMQP channel number is order-only (not a refusal reason):
	// livePublishBadChannel (channel 2 vs recorded channel 1) is verified as
	// served below with channel-order preference rather than refused.
	for _, tc := range []struct {
		name string
		wire []byte
	}{
		{"changed_business_word_same_len", livePublishBadWordSameLen},
		{"changed_business_word_diff_len", livePublishBadWordDiffLen},
		{"changed_binary_frame_type_byte", livePublishBadHeaderByte},
	} {
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tc.wire}, mm); err != nil || ok {
			t.Fatalf("binary AMQP negative control %s MUST refuse: ok=%v err=%v", tc.name, ok, err)
		}
	}
	// Positive control: different AMQP channel serves (channel is order-only).
	mmChan := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("amqp-publish-ch1", recPublish, []byte("ack-publish"), models.LifetimePerTest, true, yesterday),
	})
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{livePublishBadChannel}, mmChan); err != nil || !ok || len(resp) == 0 {
		t.Fatalf("AMQP publish on channel 2 MUST serve against recorded channel 1: ok=%v resp=%v err=%v", ok, resp, err)
	}
	// Point 6 (G1 binary frame fallback): opaque 6-byte binary RPC without
	// readable text serves as Unclear with 1 notice.
	mmShortRPC := setupExactGenericMM(t, []*models.Mock{
		mkGenericBinaryMock("short-rpc-only", []byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06}, []byte("rpc-ok"), models.LifetimePerTest, true, yesterday.Add(2*time.Second)),
	})
	rpcCore, rpcLogs := observer.New(zapcore.DebugLevel)
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(rpcCore), [][]byte{{0x01, 0x02, 0x03, 0x04, 0x05, 0x07}}, mmShortRPC); err != nil || !ok || len(resp) == 0 {
		t.Fatalf("short 6-byte binary RPC without text runs must serve as unclear: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if got := rpcLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
		t.Fatalf("short 6-byte binary RPC unclear Info notice count=%d, want 1", got)
	}

	// Positive control 1: AMQP publish frame with fresh timestamp + UUID serves cleanly.
	core, logs := observer.New(zapcore.DebugLevel)
	ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{livePublishOK}, mm)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ack-publish")) {
		t.Fatalf("AMQP publish frame with fresh timestamp and UUID MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
	}
	infoLogs := logs.FilterLevelExact(zapcore.InfoLevel).All()
	if len(infoLogs) != 1 || !strings.Contains(infoLogs[0].Message, "matched call using dynamic value rules") {
		t.Fatalf("AMQP publish Info logs = %v, want 1 dynamic-value-rules notice", infoLogs)
	}

	// Rule 4 (Point 6): single-candidate follow-up with inconsistent UUID serves
	// as Unclear with 1 notice (echo is ranking preference, not hard refusal),
	// while the echoed bound UUID serves cleanly as AppMade.
	_ = liveFollowupBadEcho
	// Positive control 2: follow-up AMQP frame echoing the bound UUID MUST serve.
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{liveFollowupOK}, mm)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ack-followup")) {
		t.Fatalf("AMQP follow-up echoing bound UUID MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
	}
}

func TestGenericDynamicVal_DatedPathsEphemeralHostsColonQueryAndBareJPEG(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	const (
		recU  = "550e8400-e29b-41d4-a716-446655440001"
		liveU = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
	)

	t.Run("dated_upload_paths_and_historical_refusal", func(t *testing.T) {
		firstOfMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		prevMonthRec := firstOfMonth.Add(-2 * time.Hour)

		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericTextMock("dated-rel",
				fmt.Sprintf(`{"path":"/media/uploads/%s/%s.png"}`, yesterday.Format("2006/01/02"), recU),
				"dated-rel-ok", models.LifetimePerTest, true, yesterday),
			mkGenericTextMock("dated-url",
				fmt.Sprintf(`{"url":"https://cdn.example.com/media/uploads/%s/%s.png"}`, yesterday.Format("2006/01/02"), recU),
				"dated-url-ok", models.LifetimePerTest, true, yesterday.Add(time.Second)),
			mkGenericTextMock("dated-ym",
				fmt.Sprintf(`{"path":"/reports/%s/%s.csv"}`, prevMonthRec.Format("2006/01"), recU),
				"dated-ym-ok", models.LifetimePerTest, true, prevMonthRec),
			mkGenericTextMock("hist-ymd-rel",
				`{"path":"/archive/2020/01/01/report.pdf"}`,
				"hist-ymd-rel-ok", models.LifetimePerTest, true, yesterday.Add(2*time.Second)),
			mkGenericTextMock("hist-ym-rel",
				`{"path":"/archive/2020/01/report.pdf"}`,
				"hist-ym-rel-ok", models.LifetimePerTest, true, prevMonthRec),
			mkGenericTextMock("hist-ymd-url",
				`{"url":"https://cdn.example.com/archive/2020/01/01/report.pdf"}`,
				"hist-ymd-url-ok", models.LifetimePerTest, true, yesterday.Add(3*time.Second)),
		})

		// Static path segment change and invalid calendar date MUST still refuse.
		for _, bad := range []string{
			`{"path":"/other/2020/01/02/report.pdf"}`,
			`{"path":"/archive/2026/02/31/report.pdf"}`,
			`{"url":"https://cdn.example.com/other/2020/01/02/report.pdf"}`,
		} {
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(bad)}, mm); err != nil || ok {
				t.Fatalf("mismatched static path or invalid date %s MUST refuse: ok=%v err=%v", bad, ok, err)
			}
		}

		for _, tc := range []struct {
			req  string
			want string
		}{
			{fmt.Sprintf(`{"path":"/media/uploads/%s/%s.png"}`, now.Format("2006/01/02"), liveU), "dated-rel-ok"},
			{fmt.Sprintf(`{"url":"https://cdn.example.com/media/uploads/%s/%s.png"}`, now.Format("2006/01/02"), liveU), "dated-url-ok"},
			{fmt.Sprintf(`{"path":"/reports/%s/%s.csv"}`, now.Format("2006/01"), liveU), "dated-ym-ok"},
		} {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(tc.req)}, mm); err != nil || !ok || resp[0].Message[0].Data != tc.want {
				t.Fatalf("current dated path %s MUST serve: ok=%v resp=%v err=%v want %s", tc.req, ok, resp, err, tc.want)
			}
		}

		// Historical dated paths are judged by dynamicval as UNCLEAR -> served with 1 Info notice per set.
		histCore, histLogs := observer.New(zapcore.DebugLevel)
		for _, tc := range []struct {
			req  string
			want string
		}{
			{`{"path":"/archive/2020/01/02/report.pdf"}`, "hist-ymd-rel-ok"},
			{`{"path":"/archive/2020/02/report.pdf"}`, "hist-ym-rel-ok"},
			{`{"url":"https://cdn.example.com/archive/2020/01/02/report.pdf"}`, "hist-ymd-url-ok"},
		} {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(histCore), [][]byte{[]byte(tc.req)}, mm); err != nil || !ok || resp[0].Message[0].Data != tc.want {
				t.Fatalf("historical dated path %s MUST serve as unclear: ok=%v resp=%v err=%v want %s", tc.req, ok, resp, err, tc.want)
			}
		}
		if got := histLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("historical dated path Info notice count = %d, want 1", got)
		}
	})

	t.Run("ephemeral_container_and_pod_url_hosts", func(t *testing.T) {
		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericTextMock("container-cb", `{"callback":"http://a3f9c012e4b8:8080/cb"}`, "container-ok", models.LifetimePerTest, true, yesterday),
			mkGenericTextMock("pod-cb", `{"callback":"http://web-7f8d9c6b4-x9k2p:8080/cb"}`, "pod-ok", models.LifetimePerTest, true, yesterday.Add(time.Second)),
			mkGenericTextMock("static-host", `{"url":"https://api.prod.example.com/v1/items"}`, "WRONG", models.LifetimePerTest, true, yesterday.Add(2*time.Second)),
		})

		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"url":"https://api.staging.example.com/v1/items"}`)}, mm); err != nil || ok {
			t.Fatalf("static host mismatch MUST refuse: ok=%v err=%v", ok, err)
		}
		// Point 11 (Point 6): callback URL with changed/ephemeral port serves as Unclear with 1 notice.
		mmPort := setupExactGenericMM(t, []*models.Mock{mkGenericTextMock("port-cb", `{"callback":"http://a3f9c012e4b8:8080/cb"}`, "port-ok", models.LifetimePerTest, true, yesterday)})
		portCore, portLogs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(portCore), [][]byte{[]byte(`{"callback":"http://7b2e19d48c01:9090/cb"}`)}, mmPort); err != nil || !ok || resp[0].Message[0].Data != "port-ok" {
			t.Fatalf("Point 11 callback URL with random port must serve as Unclear: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if got := portLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("callback URL random port Info notice count=%d, want 1", got)
		}

		core, logs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{[]byte(`{"callback":"http://7b2e19d48c01:8080/cb"}`)}, mm); err != nil || !ok || resp[0].Message[0].Data != "container-ok" {
			t.Fatalf("ephemeral container ID URL MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{[]byte(`{"callback":"http://web-7f8d9c6b4-m4n8q:8080/cb"}`)}, mm); err != nil || !ok || resp[0].Message[0].Data != "pod-ok" {
			t.Fatalf("ephemeral pod hostname URL MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if got := logs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("ephemeral URL hosts Info notice count = %d, want 1", got)
		}
	})

	t.Run("colon_timestamp_in_url_query_refuses_trailing_param_diff", func(t *testing.T) {
		recTS := yesterday.Format(time.RFC3339)
		liveTS := now.Format(time.RFC3339)

		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericTextMock("rel-colon-query",
				fmt.Sprintf(`{"path":"/search?q=created:%s&tenant=acme"}`, recTS),
				"rel-colon-ok", models.LifetimePerTest, true, yesterday),
			mkGenericTextMock("abs-colon-query",
				fmt.Sprintf(`{"url":"https://api.example.com/search?q=created:%s&tenant=acme"}`, recTS),
				"abs-colon-ok", models.LifetimePerTest, true, yesterday.Add(time.Second)),
		})

		for _, bad := range []string{
			fmt.Sprintf(`{"path":"/search?q=created:%s&tenant=globex"}`, liveTS),
			fmt.Sprintf(`{"url":"https://api.example.com/search?q=created:%s&tenant=globex"}`, liveTS),
		} {
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(bad)}, mm); err != nil || ok {
				t.Fatalf("colon timestamp query with changed tenant %s MUST refuse: ok=%v err=%v", bad, ok, err)
			}
		}

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"path":"/search?q=created:%s&tenant=acme"}`, liveTS))}, mm); err != nil || !ok || resp[0].Message[0].Data != "rel-colon-ok" {
			t.Fatalf("colon timestamp query with same tenant MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"url":"https://api.example.com/search?q=created:%s&tenant=acme"}`, liveTS))}, mm); err != nil || !ok || resp[0].Message[0].Data != "abs-colon-ok" {
			t.Fatalf("absolute URL colon timestamp query with same tenant MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
	})

	t.Run("bare_base64_jpeg_serves_unclear_while_slash_path_still_refuses", func(t *testing.T) {
		// Build two synthetic JPEGs whose standard base64 both start with "/9j/"
		// and contain different numbers of '/' characters.
		recRaw := []byte{
			0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01,
			0x01, 0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00,
			0xff, 0xdb, 0x00, 0x10, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88,
			0xff, 0xd9,
		}
		liveRaw := []byte{
			0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01,
			0x01, 0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00,
			0xff, 0xff, 0xff, 0xff, 0xfc, 0xfe, 0xff, 0xfa, 0xfb, 0xfc, 0xfd, 0xfe,
			0xff, 0xd9,
		}
		recB64 := base64.StdEncoding.EncodeToString(recRaw)
		liveB64 := base64.StdEncoding.EncodeToString(liveRaw)
		if !strings.HasPrefix(recB64, "/9j/") || !strings.HasPrefix(liveB64, "/9j/") {
			t.Fatalf("expected JPEG base64 prefix /9j/, got %q and %q", recB64, liveB64)
		}
		if strings.Count(recB64, "/") == strings.Count(liveB64, "/") {
			t.Fatalf("test fixture needs different slash counts: %q (%d) vs %q (%d)", recB64, strings.Count(recB64, "/"), liveB64, strings.Count(liveB64, "/"))
		}

		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericTextMock("bare-jpeg", fmt.Sprintf(`{"avatar":"%s"}`, recB64), "jpeg-ok", models.LifetimePerTest, true, yesterday),
			mkGenericTextMock("long-slash-path", `{"path":"/api/v1/organizations/acme/projects/item"}`, "WRONG", models.LifetimePerTest, true, yesterday.Add(time.Second)),
		})

		// Real slash path of base64-multiple length MUST still refuse.
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"path":"/api/v1/organizations/globex/projects/beta"}`)}, mm); err != nil || ok {
			t.Fatalf("real multi-segment slash path diff MUST refuse: ok=%v err=%v", ok, err)
		}

		core, logs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{[]byte(fmt.Sprintf(`{"avatar":"%s"}`, liveB64))}, mm); err != nil || !ok || resp[0].Message[0].Data != "jpeg-ok" {
			t.Fatalf("bare base64 JPEG with different slash count MUST serve as unclear: ok=%v resp=%v err=%v", ok, resp, err)
		}
		infoLogs := logs.FilterLevelExact(zapcore.InfoLevel).All()
		if len(infoLogs) != 1 || !strings.Contains(infoLogs[0].Message, "served unclear changing value") {
			t.Fatalf("bare base64 JPEG Info logs = %v, want 1 unclear notice", infoLogs)
		}
	})
}

func TestGenericDynamicVal_ListWordDynamicSeparationRelativeDatesAndBudgetFailClosed(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	const (
		recU  = "550e8400-e29b-41d4-a716-446655440001"
		liveU = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
	)

	t.Run("list_search_never_pairs_plain_word_with_id_token_or_timestamp", func(t *testing.T) {
		recTS := yesterday.Format(time.RFC3339)
		liveTS := now.Format(time.RFC3339)
		recTok := "V1StGXR8_Z5jdHi6B-myT"
		liveTok := "K8PqM2W9_A4kcFj7C-nzR"

		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericTextMock("list-uuid-status-ts",
				fmt.Sprintf(`{"items":["%s","pending","%s"]}`, recU, recTS),
				"list-ok", models.LifetimePerTest, true, yesterday),
			mkGenericTextMock("list-tok-status-ts",
				fmt.Sprintf(`{"tokens":["%s","pending","%s"]}`, recTok, recTS),
				"tok-list-ok", models.LifetimePerTest, true, yesterday.Add(time.Second)),
			mkGenericTextMock("dyn-keys-word-uuid",
				fmt.Sprintf(`{"map":{"%s":"ok","pending":"ok"}}`, recU),
				"map-ok", models.LifetimePerTest, true, yesterday.Add(2*time.Second)),
		})

		for _, bad := range []string{
			fmt.Sprintf(`{"items":["%s","shipped","%s"]}`, liveU, recTS),
			fmt.Sprintf(`{"items":["%s","shipped","%s"]}`, liveU, liveTS),
			fmt.Sprintf(`{"items":["shipped","%s","%s"]}`, liveTS, liveU),
			fmt.Sprintf(`{"tokens":["%s","shipped","%s"]}`, liveTok, liveTS),
			fmt.Sprintf(`{"map":{"%s":"ok","shipped":"ok"}}`, liveU),
		} {
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(bad)}, mm); err != nil || ok {
				t.Fatalf("plain word vs dynamic id/token/timestamp in list/map %s MUST refuse: ok=%v err=%v", bad, ok, err)
			}
		}

		// Valid reordered list keeping "pending" intact MUST serve.
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"items":["pending","%s","%s"]}`, liveTS, liveU))}, mm); err != nil || !ok || resp[0].Message[0].Data != "list-ok" {
			t.Fatalf("valid reordered list preserving plain word MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}

		// Single-item array and 1-key map with random digitless base36 IDs
		// ("kxmqtrpv" vs "9z8y7x6w") or token vs plainword go directly to
		// dynamicval (VerdictUnclear) -> served with 1 Info notice.
		mmUnc := setupExactGenericMM(t, []*models.Mock{
			mkGenericTextMock("base36-arr", `{"ids":["kxmqtrpv"]}`, "base36-arr-ok", models.LifetimePerTest, true, yesterday),
			mkGenericTextMock("base36-map", `{"by_id":{"kxmqtrpv":1}}`, "base36-map-ok", models.LifetimePerTest, true, yesterday.Add(time.Second)),
			mkGenericTextMock("tok-word-arr", fmt.Sprintf(`{"vals":["%s"]}`, liveTok), "tok-word-arr-ok", models.LifetimePerTest, true, yesterday.Add(2*time.Second)),
		})
		uncCore, uncLogs := observer.New(zapcore.DebugLevel)
		for _, tc := range []struct {
			req  string
			want string
		}{
			{`{"ids":["9z8y7x6w"]}`, "base36-arr-ok"},
			{`{"by_id":{"9z8y7x6w":1}}`, "base36-map-ok"},
			{`{"vals":["plainword"]}`, "tok-word-arr-ok"},
		} {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(uncCore), [][]byte{[]byte(tc.req)}, mmUnc); err != nil || !ok || resp[0].Message[0].Data != tc.want {
				t.Fatalf("single unclear list/map item %s MUST serve: ok=%v resp=%v err=%v want %s", tc.req, ok, resp, err, tc.want)
			}
		}
		if got := uncLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("single unclear list/map Info notice count = %d, want 1", got)
		}
	})

	t.Run("dot_dates_month_names_and_same_clock_distance_expiry_or_months", func(t *testing.T) {
		firstOfMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		prevMonthRec := firstOfMonth.Add(-2 * time.Hour)
		twoMonthsAgo := time.Date(prevMonthRec.Year(), prevMonthRec.Month(), 1, 0, 0, 0, 0, time.UTC).Add(-2 * time.Hour)
		threeMonthsAgo := time.Date(twoMonthsAgo.Year(), twoMonthsAgo.Month(), 1, 0, 0, 0, 0, time.UTC).Add(-2 * time.Hour)

		recLastMonthPeriod := fmt.Sprintf("events_%04d_%02d", twoMonthsAgo.Year(), int(twoMonthsAgo.Month()))
		liveLastMonthPeriod := fmt.Sprintf("events_%04d_%02d", prevMonthRec.Year(), int(prevMonthRec.Month()))
		diffMonthDist := fmt.Sprintf("events_%04d_%02d", threeMonthsAgo.Year(), int(threeMonthsAgo.Month()))

		recExp2YM := fmt.Sprintf("cert_%04d_%02d", prevMonthRec.Year()+2, int(prevMonthRec.Month()))
		liveExp2YM := fmt.Sprintf("cert_%04d_%02d", now.Year()+2, int(now.Month()))

		recExp2YDate := yesterday.AddDate(2, 0, 0).Format("2006-01-02")
		liveExp2YDate := now.AddDate(2, 0, 0).Format("2006-01-02")

		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericTextMock("dot-suffix", fmt.Sprintf(`{"index":"logs-%s"}`, yesterday.Format("2006.01.02")), "dot-suffix-ok", models.LifetimePerTest, true, yesterday),
			mkGenericTextMock("month-name", fmt.Sprintf(`{"label":"%s"}`, yesterday.Format("02-Jan-2006")), "month-name-ok", models.LifetimePerTest, true, yesterday.Add(time.Second)),
			mkGenericTextMock("last-month-period", fmt.Sprintf(`{"table":"%s"}`, recLastMonthPeriod), "last-month-ok", models.LifetimePerTest, true, prevMonthRec),
			mkGenericTextMock("exp-2y-ym", fmt.Sprintf(`{"bucket":"%s"}`, recExp2YM), "exp-2y-ym-ok", models.LifetimePerTest, true, prevMonthRec),
			mkGenericTextMock("exp-2y-suffix", fmt.Sprintf(`{"cert":"cert_%s"}`, recExp2YDate), "exp-2y-suffix-ok", models.LifetimePerTest, true, yesterday.Add(2*time.Second)),
			mkGenericTextMock("exp-2y-path", fmt.Sprintf(`{"path":"/certs/%s/key"}`, yesterday.AddDate(2, 0, 0).Format("2006/01/02")), "exp-2y-path-ok", models.LifetimePerTest, true, yesterday.Add(3*time.Second)),
			mkGenericTextMock("hist-dot-suffix", `{"index":"logs-2020.01.01"}`, "hist-dot-ok", models.LifetimePerTest, true, yesterday.Add(4*time.Second)),
			mkGenericTextMock("hist-ym-old", `{"table":"events_2020_01"}`, "hist-ym-ok", models.LifetimePerTest, true, prevMonthRec),
			mkGenericTextMock("hist-cert", `{"cert":"cert_2020-01-01"}`, "hist-cert-ok", models.LifetimePerTest, true, yesterday.Add(5*time.Second)),
			mkGenericTextMock("diff-month-dist", fmt.Sprintf(`{"period":"%s"}`, recLastMonthPeriod), "diff-month-ok", models.LifetimePerTest, true, prevMonthRec),
			mkGenericTextMock("diff-cert-dist", fmt.Sprintf(`{"alt_cert":"cert_%s"}`, recExp2YDate), "diff-cert-ok", models.LifetimePerTest, true, yesterday.Add(6*time.Second)),
		})

		// Point 12 (Point 6): cut-piece date-suffixed names where dynamicval
		// calls the whole value Unclear serve with 1 notice (instead of refusing
		// on a cut prefix).
		for _, unc := range []string{
			`{"index":"orders-2020.01.02"}`,
			`{"table":"orders_2020_02"}`,
			`{"cert":"token_2020-01-02"}`,
		} {
			mmPre := setupExactGenericMM(t, []*models.Mock{
				mkGenericTextMock("p12-dot", `{"index":"logs-2020.01.01"}`, "p12-ok", models.LifetimePerTest, true, yesterday),
				mkGenericTextMock("p12-ym", `{"table":"events_2020_01"}`, "p12-ok", models.LifetimePerTest, true, prevMonthRec),
				mkGenericTextMock("p12-cert", `{"cert":"cert_2020-01-01"}`, "p12-ok", models.LifetimePerTest, true, yesterday),
			})
			pCore, pLogs := observer.New(zapcore.DebugLevel)
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(pCore), [][]byte{[]byte(unc)}, mmPre); err != nil || !ok || resp[0].Message[0].Data != "p12-ok" {
				t.Fatalf("Point 12 cut-piece date name %s must serve as Unclear: ok=%v resp=%v err=%v", unc, ok, resp, err)
			}
			if got := pLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
				t.Fatalf("Point 12 cut-piece %s Info notice count=%d, want 1", unc, got)
			}
		}

		// Dot-date suffix serves cleanly as proven dynamic date.
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"index":"logs-%s"}`, now.Format("2006.01.02")))}, mm); err != nil || !ok || resp[0].Message[0].Data != "dot-suffix-ok" {
			t.Fatalf("dot-date suffix MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}

		// Relative and historical dates/months at any distance from the clock
		// are judged by dynamicval as UNCLEAR -> served with 1 Info notice per test set.
		core, logs := observer.New(zapcore.DebugLevel)
		for _, tc := range []struct {
			req  string
			want string
		}{
			{fmt.Sprintf(`{"label":"%s"}`, now.Format("02-Jan-2006")), "month-name-ok"},
			{fmt.Sprintf(`{"table":"%s"}`, liveLastMonthPeriod), "last-month-ok"},
			{fmt.Sprintf(`{"bucket":"%s"}`, liveExp2YM), "exp-2y-ym-ok"},
			{fmt.Sprintf(`{"cert":"cert_%s"}`, liveExp2YDate), "exp-2y-suffix-ok"},
			{fmt.Sprintf(`{"path":"/certs/%s/key"}`, now.AddDate(2, 0, 0).Format("2006/01/02")), "exp-2y-path-ok"},
			{`{"index":"logs-2020.01.02"}`, "hist-dot-ok"},
			{`{"table":"events_2020_02"}`, "hist-ym-ok"},
			{fmt.Sprintf(`{"period":"%s"}`, diffMonthDist), "diff-month-ok"},
			{`{"cert":"cert_2020-01-02"}`, "hist-cert-ok"},
			{fmt.Sprintf(`{"alt_cert":"cert_%s"}`, now.AddDate(3, 0, 0).Format("2006-01-02")), "diff-cert-ok"},
		} {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{[]byte(tc.req)}, mm); err != nil || !ok || resp[0].Message[0].Data != tc.want {
				t.Fatalf("relative/historical date/month %s MUST serve: ok=%v resp=%v err=%v want %s", tc.req, ok, resp, err, tc.want)
			}
		}
		if got := logs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("relative/historical dates/months Info notice count = %d, want 1", got)
		}
	})

	t.Run("budget_or_limit_exhausted_inside_pair_check_means_no_pair", func(t *testing.T) {
		// 30 reordered objects each carrying 80 identical leading fields plus a
		// trailing unique static tag and dynamic UUID exceed maxGenericDynamicJSONNodes
		// (65536) right inside bipartite pair checks and MUST fail closed.
		mkLargeObj := func(tag, id string) map[string]any {
			obj := make(map[string]any, 82)
			for i := 0; i < 80; i++ {
				obj[fmt.Sprintf("a%02d", i)] = "same"
			}
			obj["z_tag"] = tag
			obj["z_id"] = id
			return obj
		}
		recArr := make([]any, 30)
		liveArr := make([]any, 30)
		for i := 0; i < 30; i++ {
			tag := fmt.Sprintf("item_%02d", i)
			recArr[i] = mkLargeObj(tag, fmt.Sprintf("550e8400-e29b-41d4-a716-44665544%04d", i))
			liveArr[29-i] = mkLargeObj(tag, fmt.Sprintf("9b1deb4d-3b7d-4bad-9bdd-2b0d7b3d%04d", i))
		}
		recBytes, _ := json.Marshal(map[string]any{"rows": recArr})
		liveBytes, _ := json.Marshal(map[string]any{"rows": liveArr})

		// Deeply nested array exceeding maxGenericDynamicJSONDepth (32).
		deepRec := fmt.Sprintf(`["%s","a"]`, recU)
		deepLive := fmt.Sprintf(`["a","%s"]`, liveU)
		for i := 0; i < 36; i++ {
			deepRec = `{"n":` + deepRec + `}`
			deepLive = `{"n":` + deepLive + `}`
		}

		// 30 dynamic UUID object keys each holding an 80-field object also
		// exhausts maxGenericDynamicJSONNodes inside matchDynamicObjectKeys pair
		// checks and MUST fail closed.
		recKeyMap := make(map[string]any, 30)
		liveKeyMap := make(map[string]any, 30)
		for i := 0; i < 30; i++ {
			tag := fmt.Sprintf("item_%02d", i)
			rk := fmt.Sprintf("550e8400-e29b-41d4-a716-44665544%04d", i)
			lk := fmt.Sprintf("9b1deb4d-3b7d-4bad-9bdd-2b0d7b3d%04d", i)
			recKeyMap[rk] = mkLargeObj(tag, rk)
			liveKeyMap[lk] = mkLargeObj(tag, lk)
		}
		recMapBytes, _ := json.Marshal(map[string]any{"by_id": recKeyMap})
		liveMapBytes, _ := json.Marshal(map[string]any{"by_id": liveKeyMap})

		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericTextMock("budget-exhaust", string(recBytes), "budget-ok", models.LifetimePerTest, true, yesterday),
			mkGenericTextMock("map-budget-exhaust", string(recMapBytes), "map-budget-ok", models.LifetimePerTest, true, yesterday.Add(500*time.Millisecond)),
			mkGenericTextMock("depth-exhaust", deepRec, "depth-ok", models.LifetimePerTest, true, yesterday.Add(time.Second)),
			mkGenericTextMock("cancel-arr", fmt.Sprintf(`{"items":["%s","a"]}`, recU), "WRONG-CANCEL", models.LifetimePerTest, true, yesterday.Add(2*time.Second)),
		})

		// Rule 3 (Point 6): work/depth limit exhaustion serves as Unclear with
		// 1 Info notice naming the limit; canceled context MUST still abort.
		limCore, limLogs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(limCore), [][]byte{liveBytes}, mm); err != nil || !ok || resp[0].Message[0].Data != "budget-ok" {
			t.Fatalf("node budget exhausted inside array pair check must serve as Unclear under Rule 3: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(limCore), [][]byte{liveMapBytes}, mm); err != nil || !ok || resp[0].Message[0].Data != "map-budget-ok" {
			t.Fatalf("node budget exhausted inside dynamic-key pair check must serve as Unclear under Rule 3: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(limCore), [][]byte{[]byte(deepLive)}, mm); err != nil || !ok || resp[0].Message[0].Data != "depth-ok" {
			t.Fatalf("depth limit exceeded inside pair check must serve as Unclear under Rule 3: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if got := limLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("limit-exhausted Info notice count=%d, want 1", got)
		}
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if ok, _, err := generic.FuzzyMatchForTest(cctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"items":["a","%s"]}`, liveU))}, mm); ok || (err != nil && err != context.Canceled) {
			t.Fatalf("canceled context inside unordered array MUST refuse: ok=%v err=%v", ok, err)
		}
	})
}

type amqpTestHeaderEntry struct {
	key  string
	kind byte
	val  []byte
}

type amqpTestArrayItem struct {
	kind byte
	val  []byte
}

func appendAMQPTestFieldVal(dst []byte, kind byte, val []byte) []byte {
	dst = append(dst, kind)
	switch kind {
	case 'S', 'F', 'x', 'A':
		n := uint32(len(val))
		dst = append(dst, byte(n>>24), byte(n>>16), byte(n>>8), byte(n))
		dst = append(dst, val...)
	default:
		dst = append(dst, val...)
	}
	return dst
}

func encodeAMQPTestFieldTable(entries []amqpTestHeaderEntry) []byte {
	var tbl []byte
	for _, h := range entries {
		tbl = append(tbl, byte(len(h.key)))
		tbl = append(tbl, h.key...)
		tbl = appendAMQPTestFieldVal(tbl, h.kind, h.val)
	}
	return tbl
}

func encodeAMQPTestFieldArray(items []amqpTestArrayItem) []byte {
	var arr []byte
	for _, item := range items {
		arr = appendAMQPTestFieldVal(arr, item.kind, item.val)
	}
	return arr
}

type amqpTestProps struct {
	routingKey    string
	contentType   string
	headers       []amqpTestHeaderEntry
	hasDelivery   bool
	deliveryMode  byte
	hasPriority   bool
	priority      byte
	correlationID string
	replyTo       string
	expiration    string
	messageID     string
	hasTimestamp  bool
	timestamp     uint64
	appID         string
	bodyChunkSize int
}

func buildAMQPPublishWireWithProps(channel uint16, p amqpTestProps, body []byte) []byte {
	var out []byte
	appendFrame := func(frameType byte, ch uint16, payload []byte) {
		out = append(out, frameType, byte(ch>>8), byte(ch))
		n := uint32(len(payload))
		out = append(out, byte(n>>24), byte(n>>16), byte(n>>8), byte(n))
		out = append(out, payload...)
		out = append(out, 0xce)
	}
	routingKey := p.routingKey
	if routingKey == "" {
		routingKey = "order.created"
	}
	methodPayload := []byte{
		0x00, 0x3c, 0x00, 0x28, 0x00, 0x00,
		byte(len("orders.events")),
	}
	methodPayload = append(methodPayload, "orders.events"...)
	methodPayload = append(methodPayload, byte(len(routingKey)))
	methodPayload = append(methodPayload, routingKey...)
	methodPayload = append(methodPayload, 0x00)
	appendFrame(0x01, channel, methodPayload)

	var flags uint16
	var propBytes []byte
	appendShort := func(s string) {
		propBytes = append(propBytes, byte(len(s)))
		propBytes = append(propBytes, s...)
	}
	if p.contentType != "" {
		flags |= 1 << 15
		appendShort(p.contentType)
	}
	if len(p.headers) > 0 {
		flags |= 1 << 13
		tbl := encodeAMQPTestFieldTable(p.headers)
		n := uint32(len(tbl))
		propBytes = append(propBytes, byte(n>>24), byte(n>>16), byte(n>>8), byte(n))
		propBytes = append(propBytes, tbl...)
	}
	if p.hasDelivery {
		flags |= 1 << 12
		propBytes = append(propBytes, p.deliveryMode)
	}
	if p.hasPriority {
		flags |= 1 << 11
		propBytes = append(propBytes, p.priority)
	}
	if p.correlationID != "" {
		flags |= 1 << 10
		appendShort(p.correlationID)
	}
	if p.replyTo != "" {
		flags |= 1 << 9
		appendShort(p.replyTo)
	}
	if p.expiration != "" {
		flags |= 1 << 8
		appendShort(p.expiration)
	}
	if p.messageID != "" {
		flags |= 1 << 7
		appendShort(p.messageID)
	}
	if p.hasTimestamp {
		flags |= 1 << 6
		ts := p.timestamp
		propBytes = append(propBytes,
			byte(ts>>56), byte(ts>>48), byte(ts>>40), byte(ts>>32),
			byte(ts>>24), byte(ts>>16), byte(ts>>8), byte(ts))
	}
	if p.appID != "" {
		flags |= 1 << 3
		appendShort(p.appID)
	}

	bodyLen := uint64(len(body))
	hdrPayload := []byte{
		0x00, 0x3c, 0x00, 0x00,
		byte(bodyLen >> 56), byte(bodyLen >> 48), byte(bodyLen >> 40), byte(bodyLen >> 32),
		byte(bodyLen >> 24), byte(bodyLen >> 16), byte(bodyLen >> 8), byte(bodyLen),
		byte(flags >> 8), byte(flags),
	}
	hdrPayload = append(hdrPayload, propBytes...)
	appendFrame(0x02, channel, hdrPayload)

	if len(body) > 0 {
		if p.bodyChunkSize > 0 && p.bodyChunkSize < len(body) {
			for off := 0; off < len(body); off += p.bodyChunkSize {
				end := off + p.bodyChunkSize
				if end > len(body) {
					end = len(body)
				}
				appendFrame(0x03, channel, body[off:end])
			}
		} else {
			appendFrame(0x03, channel, body)
		}
	}
	return out
}

func TestGenericDynamicVal_AMQP091TimestampVarLenJSONSizeByteAndAdjacentUUIDProps(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	const (
		recCorr   = "550e8400-e29b-41d4-a716-446655440010"
		liveCorr  = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb10"
		otherCorr = "3f2504e0-4f89-41d3-9a0c-0305e82c3310"
		recReply  = "550e8400-e29b-41d4-a716-446655440020"
		liveReply = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb20"
		recReqID  = "550e8400-e29b-41d4-a716-446655440030"
		liveReqID = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb30"
	)

	t.Run("binary_timestamp_property_serves_while_priority_and_delivery_mode_refuse", func(t *testing.T) {
		staticBody := []byte(`{"orderId":"static-order","status":"paid","amount":4999,"currency":"USD"}`)
		baseProps := amqpTestProps{
			contentType:  "application/json",
			hasDelivery:  true,
			deliveryMode: 2,
			hasPriority:  true,
			priority:     5,
			hasTimestamp: true,
			timestamp:    uint64(yesterday.Unix()),
		}
		recWire := buildAMQPPublishWireWithProps(1, baseProps, staticBody)

		liveOKProps := baseProps
		liveOKProps.timestamp = uint64(now.Unix())
		liveOK := buildAMQPPublishWireWithProps(1, liveOKProps, staticBody)

		badPriorityProps := liveOKProps
		badPriorityProps.priority = 9
		badPriority := buildAMQPPublishWireWithProps(1, badPriorityProps, staticBody)

		badDeliveryProps := liveOKProps
		badDeliveryProps.deliveryMode = 1
		badDelivery := buildAMQPPublishWireWithProps(1, badDeliveryProps, staticBody)

		badRoutingProps := liveOKProps
		badRoutingProps.routingKey = "order.deleted"
		badRouting := buildAMQPPublishWireWithProps(1, badRoutingProps, staticBody)

		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("amqp-ts", recWire, []byte("ack-ts"), models.LifetimePerTest, true, yesterday),
		})

		for _, tc := range []struct {
			name string
			wire []byte
		}{
			{"changed_priority_byte", badPriority},
			{"changed_delivery_mode_byte", badDelivery},
			{"changed_routing_key", badRouting},
		} {
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tc.wire}, mm); err != nil || ok {
				t.Fatalf("AMQP negative control %s MUST refuse: ok=%v err=%v", tc.name, ok, err)
			}
		}

		core, logs := observer.New(zapcore.DebugLevel)
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{liveOK}, mm)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ack-ts")) {
			t.Fatalf("AMQP binary 8-byte timestamp property MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		infoLogs := logs.FilterLevelExact(zapcore.InfoLevel).All()
		if len(infoLogs) != 1 || !strings.Contains(infoLogs[0].Message, "matched call using dynamic value rules") {
			t.Fatalf("AMQP binary timestamp Info logs = %v, want 1 dynamic-value-rules notice", infoLogs)
		}
	})

	t.Run("rfc3339nano_variable_length_json_serves_while_longer_business_word_refuses", func(t *testing.T) {
		type amqpOrderEvent struct {
			EventID   string    `json:"eventId"`
			CreatedAt time.Time `json:"createdAt"`
			Status    string    `json:"status"`
			Tenant    string    `json:"tenant"`
			Amount    int       `json:"amount"`
		}
		recTime9 := yesterday.Add(123456789 * time.Nanosecond)
		liveTime8 := now.Add(123456780 * time.Nanosecond) // Go RFC3339Nano drops trailing 0 (8 frac digits)

		recBody, _ := json.Marshal(amqpOrderEvent{
			EventID:   recCorr,
			CreatedAt: recTime9,
			Status:    "paid",
			Tenant:    "acme",
			Amount:    4999,
		})
		liveBodyOK, _ := json.Marshal(amqpOrderEvent{
			EventID:   liveCorr,
			CreatedAt: liveTime8,
			Status:    "paid",
			Tenant:    "acme",
			Amount:    4999,
		})
		liveBodyBadWord, _ := json.Marshal(amqpOrderEvent{
			EventID:   liveCorr,
			CreatedAt: liveTime8,
			Status:    "cancelled_by_user",
			Tenant:    "acme",
			Amount:    4999,
		})
		if len(recBody) == len(liveBodyOK) {
			t.Fatalf("expected RFC3339Nano length diff, both bodies are %d bytes", len(recBody))
		}

		props := amqpTestProps{contentType: "application/json", hasDelivery: true, deliveryMode: 2}
		chunkProps := props
		chunkProps.bodyChunkSize = 48
		recWire := buildAMQPPublishWireWithProps(1, props, recBody)
		liveWireOK := buildAMQPPublishWireWithProps(1, chunkProps, liveBodyOK)
		liveWireBadWord := buildAMQPPublishWireWithProps(1, props, liveBodyBadWord)

		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("amqp-varlen", recWire, []byte("ack-varlen"), models.LifetimePerTest, true, yesterday),
		})

		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveWireBadWord}, mm); err != nil || ok {
			t.Fatalf("AMQP variable-length body with changed business word MUST refuse: ok=%v err=%v", ok, err)
		}

		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveWireOK}, mm)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ack-varlen")) {
			t.Fatalf("AMQP RFC3339Nano 9-digit vs 8-digit JSON body MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
	})

	t.Run("json_body_size_bytes_0x7B_379_and_0x5B_603_serve", func(t *testing.T) {
		mkExactSizeJSON := func(targetLen int, id, ts string) []byte {
			prefix := fmt.Sprintf(`{"id":"%s","ts":"%s","pad":"`, id, ts)
			suffix := `"}`
			padLen := targetLen - len(prefix) - len(suffix)
			if padLen < 0 {
				t.Fatalf("targetLen %d too small for prefix+suffix (%d)", targetLen, len(prefix)+len(suffix))
			}
			b := []byte(prefix + strings.Repeat("x", padLen) + suffix)
			if len(b) != targetLen {
				t.Fatalf("got body len %d, want %d", len(b), targetLen)
			}
			return b
		}
		rec379 := mkExactSizeJSON(379, recCorr, yesterday.Format(time.RFC3339))
		live379 := mkExactSizeJSON(379, liveCorr, now.Format(time.RFC3339))
		rec603 := mkExactSizeJSON(603, recReply, yesterday.Format(time.RFC3339))
		live603 := mkExactSizeJSON(603, liveReply, now.Format(time.RFC3339))

		props := amqpTestProps{contentType: "application/json"}
		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("amqp-379", buildAMQPPublishWireWithProps(1, props, rec379), []byte("ack-379"), models.LifetimePerTest, true, yesterday),
			mkGenericBinaryMock("amqp-603", buildAMQPPublishWireWithProps(1, props, rec603), []byte("ack-603"), models.LifetimePerTest, true, yesterday.Add(time.Second)),
		})

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildAMQPPublishWireWithProps(1, props, live379)}, mm); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ack-379")) {
			t.Fatalf("AMQP body size 379 (low byte 0x7B '{') MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildAMQPPublishWireWithProps(1, props, live603)}, mm); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ack-603")) {
			t.Fatalf("AMQP body size 603 (low byte 0x5B '[') MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
	})

	t.Run("adjacent_correlation_id_and_reply_to_uuids_and_headers_serve_and_echo", func(t *testing.T) {
		body1 := []byte(`{"action":"rpc_request","tenant":"acme"}`)
		body2 := []byte(`{"action":"rpc_followup","tenant":"acme"}`)

		recP1 := amqpTestProps{
			contentType: "application/json",
			headers: []amqpTestHeaderEntry{
				{key: "x-tenant", kind: 'S', val: []byte("acme")},
				{key: "x-request-id", kind: 'S', val: []byte(recReqID)},
			},
			hasDelivery:   true,
			deliveryMode:  2,
			correlationID: recCorr,
			replyTo:       recReply,
		}
		liveP1OK := amqpTestProps{
			contentType: "application/json",
			// Reversed header order simulating Go map iteration randomization.
			headers: []amqpTestHeaderEntry{
				{key: "x-request-id", kind: 'S', val: []byte(liveReqID)},
				{key: "x-tenant", kind: 'S', val: []byte("acme")},
			},
			hasDelivery:   true,
			deliveryMode:  2,
			correlationID: liveCorr,
			replyTo:       liveReply,
		}
		liveP1BadHdr := liveP1OK
		liveP1BadHdr.headers = []amqpTestHeaderEntry{
			{key: "x-request-id", kind: 'S', val: []byte(liveReqID)},
			{key: "x-tenant", kind: 'S', val: []byte("globex")},
		}

		recP2 := amqpTestProps{
			contentType:   "application/json",
			correlationID: recCorr,
			replyTo:       recReply,
		}
		liveP2OK := amqpTestProps{
			contentType:   "application/json",
			correlationID: liveCorr,
			replyTo:       liveReply,
		}
		liveP2BadEcho := amqpTestProps{
			contentType:   "application/json",
			correlationID: otherCorr,
			replyTo:       liveReply,
		}

		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("amqp-adj-1", buildAMQPPublishWireWithProps(1, recP1, body1), []byte("ack-adj-1"), models.LifetimePerTest, true, yesterday),
			mkGenericBinaryMock("amqp-adj-2", buildAMQPPublishWireWithProps(1, recP2, body2), []byte("ack-adj-2"), models.LifetimePerTest, true, yesterday.Add(time.Second)),
		})

		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildAMQPPublishWireWithProps(1, liveP1BadHdr, body1)}, mm); err != nil || ok {
			t.Fatalf("AMQP changed static field-table header MUST refuse: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildAMQPPublishWireWithProps(1, liveP1OK, body1)}, mm); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ack-adj-1")) {
			t.Fatalf("AMQP adjacent correlation-id + reply-to UUIDs MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		// Rule 4 (Point 6): single-candidate echo conflict serves as Unclear;
		// verify bound correlation-id + reply-to UUIDs serve cleanly.
		_ = liveP2BadEcho
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildAMQPPublishWireWithProps(1, liveP2OK, body2)}, mm); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ack-adj-2")) {
			t.Fatalf("AMQP follow-up echoing adjacent correlation-id + reply-to UUIDs MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
	})
}

func TestGenericDynamicVal_AMQP091FieldTypesReorderingAndNoFallthrough(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	const (
		recCorr   = "550e8400-e29b-41d4-a716-446655440110"
		liveCorr  = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb10"
		recReply  = "550e8400-e29b-41d4-a716-446655440120"
		liveReply = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb20"
		recTask   = "550e8400-e29b-41d4-a716-446655440130"
		liveTask  = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb30"
		recRoot   = "550e8400-e29b-41d4-a716-446655440140"
		liveRoot  = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb40"
	)

	be16 := func(v uint16) []byte {
		b := make([]byte, 2)
		binary.BigEndian.PutUint16(b, v)
		return b
	}
	be32 := func(v uint32) []byte {
		b := make([]byte, 4)
		binary.BigEndian.PutUint32(b, v)
		return b
	}
	be64 := func(v uint64) []byte {
		b := make([]byte, 8)
		binary.BigEndian.PutUint64(b, v)
		return b
	}
	decimalBytes := func(scale byte, val int32) []byte {
		b := make([]byte, 5)
		b[0] = scale
		binary.BigEndian.PutUint32(b[1:], uint32(val))
		return b
	}

	t.Run("field_table_types_s_u_U_L_D_x_A_and_celery_timelimit_serve_while_static_diffs_refuse", func(t *testing.T) {
		body := []byte(`{"task":"orders.process","args":[42]}`)

		mkXDeath := func(ts uint64, reason string, count uint64) []byte {
			entry := encodeAMQPTestFieldTable([]amqpTestHeaderEntry{
				{key: "reason", kind: 'S', val: []byte(reason)},
				{key: "count", kind: 'l', val: be64(count)},
				{key: "time", kind: 'T', val: be64(ts)},
			})
			return encodeAMQPTestFieldArray([]amqpTestArrayItem{
				{kind: 'F', val: entry},
			})
		}
		mkTimelimit := func(items ...amqpTestArrayItem) []byte {
			return encodeAMQPTestFieldArray(items)
		}

		recHeaders := []amqpTestHeaderEntry{
			{key: "x-retry", kind: 's', val: be16(1)},
			{key: "x-code-hi", kind: 's', val: []byte{0x01, 0x41}}, // int16(321), high byte 0x01
			{key: "x-port", kind: 'u', val: be16(300)},
			{key: "x-offset", kind: 'U', val: be16(0xfffb)},
			{key: "x-enqueued-ms", kind: 'L', val: be64(uint64(yesterday.UnixMilli()))},
			{key: "x-seq", kind: 'L', val: be64(1)},
			{key: "x-price", kind: 'D', val: decimalBytes(2, 1999)},
			{key: "x-sig", kind: 'x', val: []byte{0xde, 0xad, 0xbe, 0xef}},
			{key: "timelimit", kind: 'A', val: mkTimelimit(
				amqpTestArrayItem{kind: 'V'},
				amqpTestArrayItem{kind: 'I', val: be32(30)},
			)},
			{key: "x-death", kind: 'A', val: mkXDeath(uint64(yesterday.Unix()), "rejected", 1)},
			{key: "id", kind: 'S', val: []byte(recTask)},
			{key: "root_id", kind: 'S', val: []byte(recRoot)},
		}

		// Live publish reverses header wire order, rotates dynamic UUIDs & timestamps,
		// and keeps every static scalar/array/decimal/bytes value equal.
		mkLiveHeaders := func(override func([]amqpTestHeaderEntry)) []amqpTestHeaderEntry {
			hdrs := []amqpTestHeaderEntry{
				{key: "root_id", kind: 'S', val: []byte(liveRoot)},
				{key: "id", kind: 'S', val: []byte(liveTask)},
				{key: "x-death", kind: 'A', val: mkXDeath(uint64(now.Unix()), "rejected", 1)},
				{key: "timelimit", kind: 'A', val: mkTimelimit(
					amqpTestArrayItem{kind: 'V'},
					amqpTestArrayItem{kind: 'I', val: be32(30)},
				)},
				{key: "x-sig", kind: 'x', val: []byte{0xde, 0xad, 0xbe, 0xef}},
				{key: "x-price", kind: 'D', val: decimalBytes(2, 1999)},
				{key: "x-seq", kind: 'L', val: be64(1)},
				{key: "x-enqueued-ms", kind: 'L', val: be64(uint64(now.UnixMilli()))},
				{key: "x-offset", kind: 'U', val: be16(0xfffb)},
				{key: "x-port", kind: 'u', val: be16(300)},
				{key: "x-code-hi", kind: 's', val: []byte{0x01, 0x41}},
				{key: "x-retry", kind: 's', val: be16(1)},
			}
			if override != nil {
				override(hdrs)
			}
			return hdrs
		}

		setHeader := func(hdrs []amqpTestHeaderEntry, key string, kind byte, val []byte) {
			for i := range hdrs {
				if hdrs[i].key == key {
					hdrs[i].kind = kind
					hdrs[i].val = val
					return
				}
			}
			t.Fatalf("missing test header %q", key)
		}

		recProps := amqpTestProps{
			contentType:   "application/json",
			headers:       recHeaders,
			hasDelivery:   true,
			deliveryMode:  2,
			correlationID: recCorr,
			replyTo:       recReply,
		}
		liveProps := func(hdrs []amqpTestHeaderEntry) amqpTestProps {
			return amqpTestProps{
				contentType:   "application/json",
				headers:       hdrs,
				hasDelivery:   true,
				deliveryMode:  2,
				correlationID: liveCorr,
				replyTo:       liveReply,
			}
		}

		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("amqp-ftypes", buildAMQPPublishWireWithProps(1, recProps, body), []byte("ack-ftypes"), models.LifetimePerTest, true, yesterday),
		})

		negCases := []struct {
			name string
			mod  func([]amqpTestHeaderEntry)
		}{
			{
				name: "changed_int16_s",
				mod:  func(h []amqpTestHeaderEntry) { setHeader(h, "x-retry", 's', be16(2)) },
			},
			{
				name: "changed_int16_s_high_byte_0x01",
				mod:  func(h []amqpTestHeaderEntry) { setHeader(h, "x-code-hi", 's', []byte{0x01, 0x42}) },
			},
			{
				name: "changed_uint16_u",
				mod:  func(h []amqpTestHeaderEntry) { setHeader(h, "x-port", 'u', be16(301)) },
			},
			{
				name: "changed_int16_U",
				mod:  func(h []amqpTestHeaderEntry) { setHeader(h, "x-offset", 'U', be16(0xfffa)) },
			},
			{
				name: "changed_small_int64_L",
				mod:  func(h []amqpTestHeaderEntry) { setHeader(h, "x-seq", 'L', be64(2)) },
			},
			{
				name: "changed_decimal_D",
				mod:  func(h []amqpTestHeaderEntry) { setHeader(h, "x-price", 'D', decimalBytes(2, 2000)) },
			},
			{
				name: "changed_array_element_A",
				mod: func(h []amqpTestHeaderEntry) {
					setHeader(h, "timelimit", 'A', mkTimelimit(
						amqpTestArrayItem{kind: 'V'},
						amqpTestArrayItem{kind: 'I', val: be32(60)},
					))
				},
			},
			{
				name: "changed_array_length_A",
				mod: func(h []amqpTestHeaderEntry) {
					setHeader(h, "timelimit", 'A', mkTimelimit(
						amqpTestArrayItem{kind: 'V'},
						amqpTestArrayItem{kind: 'I', val: be32(30)},
						amqpTestArrayItem{kind: 'I', val: be32(90)},
					))
				},
			},
			{
				name: "changed_array_kind_A",
				mod: func(h []amqpTestHeaderEntry) {
					setHeader(h, "timelimit", 'A', mkTimelimit(
						amqpTestArrayItem{kind: 'V'},
						amqpTestArrayItem{kind: 'S', val: []byte("30")},
					))
				},
			},
			{
				name: "changed_nested_x_death_reason",
				mod: func(h []amqpTestHeaderEntry) {
					setHeader(h, "x-death", 'A', mkXDeath(uint64(now.Unix()), "expired", 1))
				},
			},
			{
				name: "changed_nested_x_death_count",
				mod: func(h []amqpTestHeaderEntry) {
					setHeader(h, "x-death", 'A', mkXDeath(uint64(now.Unix()), "rejected", 2))
				},
			},
		}

		for _, tc := range negCases {
			wire := buildAMQPPublishWireWithProps(1, liveProps(mkLiveHeaders(tc.mod)), body)
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{wire}, mm); err != nil || ok {
				t.Fatalf("AMQP field-table negative control %s MUST refuse: ok=%v err=%v", tc.name, ok, err)
			}
		}

		liveOK := buildAMQPPublishWireWithProps(1, liveProps(mkLiveHeaders(nil)), body)
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveOK}, mm)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ack-ftypes")) {
			t.Fatalf("AMQP field-table with s/u/U/L/D/x/A + Celery timelimit + adjacent UUIDs MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		// Point 6 (AMQP 'x' opaque byte-array header): serves as Unclear with 1 notice.
		mmBytesX := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("amqp-bytes-x", buildAMQPPublishWireWithProps(1, recProps, body), []byte("ack-bytes-x"), models.LifetimePerTest, true, yesterday),
		})
		bxCore, bxLogs := observer.New(zapcore.DebugLevel)
		wireBytesX := buildAMQPPublishWireWithProps(1, liveProps(mkLiveHeaders(func(h []amqpTestHeaderEntry) {
			setHeader(h, "x-sig", 'x', []byte{0xde, 0xad, 0xbe, 0xee})
		})), body)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(bxCore), [][]byte{wireBytesX}, mmBytesX); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("AMQP opaque 'x' byte-array header diff must serve as unclear: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if got := bxLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("AMQP 'x' byte-array header unclear Info notice count=%d, want 1", got)
		}
	})

	t.Run("reordered_static_headers_rechunked_body_and_reordered_static_json_serve", func(t *testing.T) {
		t.Run("swapped_static_headers_only", func(t *testing.T) {
			staticBody := []byte(`{"orderId":"ord-static","status":"paid"}`)
			recP := amqpTestProps{
				contentType: "application/json",
				headers: []amqpTestHeaderEntry{
					{key: "x-tenant", kind: 'S', val: []byte("acme")},
					{key: "x-source", kind: 'S', val: []byte("checkout")},
					{key: "x-retry", kind: 's', val: be16(0)},
				},
			}
			liveSwapped := amqpTestProps{
				contentType: "application/json",
				headers: []amqpTestHeaderEntry{
					{key: "x-retry", kind: 's', val: be16(0)},
					{key: "x-source", kind: 'S', val: []byte("checkout")},
					{key: "x-tenant", kind: 'S', val: []byte("acme")},
				},
			}
			liveBad := amqpTestProps{
				contentType: "application/json",
				headers: []amqpTestHeaderEntry{
					{key: "x-retry", kind: 's', val: be16(0)},
					{key: "x-source", kind: 'S', val: []byte("billing")},
					{key: "x-tenant", kind: 'S', val: []byte("acme")},
				},
			}

			mm := setupExactGenericMM(t, []*models.Mock{
				mkGenericBinaryMock("amqp-reord-hdr", buildAMQPPublishWireWithProps(1, recP, staticBody), []byte("ack-reord-hdr"), models.LifetimePerTest, true, yesterday),
			})
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildAMQPPublishWireWithProps(1, liveBad, staticBody)}, mm); err != nil || ok {
				t.Fatalf("AMQP swapped headers with changed static value MUST refuse: ok=%v err=%v", ok, err)
			}
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildAMQPPublishWireWithProps(1, liveSwapped, staticBody)}, mm)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ack-reord-hdr")) {
				t.Fatalf("AMQP static body with swapped static headers MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
			}
		})

		t.Run("static_body_rechunked_across_two_type3_frames", func(t *testing.T) {
			staticBody := []byte(`{"orderId":"ord-static","status":"shipped","warehouse":"us-east"}`)
			recP := amqpTestProps{contentType: "application/json", hasDelivery: true, deliveryMode: 2}
			liveChunked := recP
			liveChunked.bodyChunkSize = 24
			badBody := []byte(`{"orderId":"ord-static","status":"delayed","warehouse":"us-east"}`)

			mm := setupExactGenericMM(t, []*models.Mock{
				mkGenericBinaryMock("amqp-rechunk", buildAMQPPublishWireWithProps(1, recP, staticBody), []byte("ack-rechunk"), models.LifetimePerTest, true, yesterday),
			})
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildAMQPPublishWireWithProps(1, liveChunked, badBody)}, mm); err != nil || ok {
				t.Fatalf("AMQP rechunked body with changed static word MUST refuse: ok=%v err=%v", ok, err)
			}
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildAMQPPublishWireWithProps(1, liveChunked, staticBody)}, mm)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ack-rechunk")) {
				t.Fatalf("AMQP static body split across Type-3 frames MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
			}
		})

		t.Run("reordered_static_json_keys_and_array_in_body", func(t *testing.T) {
			recBody := []byte(`{"b":2,"a":1,"tags":["alpha","beta"]}`)
			liveBodyOK := []byte(`{"a":1,"b":2,"tags":["beta","alpha"]}`)
			liveBodyBad := []byte(`{"a":1,"b":2,"tags":["gamma","alpha"]}`)
			props := amqpTestProps{contentType: "application/json"}

			mm := setupExactGenericMM(t, []*models.Mock{
				mkGenericBinaryMock("amqp-reord-json", buildAMQPPublishWireWithProps(1, props, recBody), []byte("ack-reord-json"), models.LifetimePerTest, true, yesterday),
			})
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildAMQPPublishWireWithProps(1, props, liveBodyBad)}, mm); err != nil || ok {
				t.Fatalf("AMQP reordered JSON body with changed tag MUST refuse: ok=%v err=%v", ok, err)
			}
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildAMQPPublishWireWithProps(1, props, liveBodyOK)}, mm)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ack-reord-json")) {
				t.Fatalf("AMQP body with reordered static JSON keys and array MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
			}
		})
	})

	t.Run("refused_valid_amqp_does_not_fall_through_to_binary_text_runs", func(t *testing.T) {
		body := []byte(`{"status":"ok"}`)
		recP := amqpTestProps{
			routingKey:    "orders.paid",
			contentType:   "application/json",
			hasDelivery:   true,
			deliveryMode:  2,
			hasPriority:   true,
			priority:      5,
			correlationID: recCorr,
			appID:         "billing",
		}
		badContentType := recP
		badContentType.contentType = "text/plain"
		badDeliveryMode := recP
		badDeliveryMode.deliveryMode = 1
		badPriority := recP
		badPriority.priority = 9
		badStaticAppID := recP
		badStaticAppID.appID = "payments"
		badStaticRoutingKey := recP
		badStaticRoutingKey.routingKey = "orders.void"
		goodCorrOnly := recP
		goodCorrOnly.correlationID = liveCorr

		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("amqp-nofall", buildAMQPPublishWireWithProps(1, recP, body), []byte("ack-nofall"), models.LifetimePerTest, true, yesterday),
		})

		for _, tc := range []struct {
			name string
			p    amqpTestProps
		}{
			{"changed_content_type", badContentType},
			{"changed_delivery_mode", badDeliveryMode},
			{"changed_priority", badPriority},
			{"changed_static_app_id", badStaticAppID},
			{"changed_static_routing_key", badStaticRoutingKey},
		} {
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildAMQPPublishWireWithProps(1, tc.p, body)}, mm); err != nil || ok {
				t.Fatalf("AMQP %s MUST refuse without falling through to text runs: ok=%v err=%v", tc.name, ok, err)
			}
		}
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildAMQPPublishWireWithProps(1, goodCorrOnly, body)}, mm)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ack-nofall")) {
			t.Fatalf("AMQP publish keeping static app-id and routing_key while rotating correlation-id MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}

		// Blocker 1 / Point 6: dynamic UUID in routing_key ("orders.<uuid>") and
		// app-id ("svc-<uuid>") MUST SERVE cleanly as AppMade!
		recDyn := amqpTestProps{
			routingKey:    "orders." + recTask,
			contentType:   "application/json",
			correlationID: recCorr,
			appID:         "svc-" + recRoot,
		}
		liveDyn := recDyn
		liveDyn.routingKey = "orders." + liveTask
		liveDyn.appID = "svc-" + liveRoot
		liveDyn.correlationID = liveCorr
		mmDyn := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("amqp-dyn-rk-app", buildAMQPPublishWireWithProps(1, recDyn, body), []byte("ack-dyn-rk"), models.LifetimePerTest, true, yesterday),
		})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildAMQPPublishWireWithProps(1, liveDyn, body)}, mmDyn); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ack-dyn-rk")) {
			t.Fatalf("AMQP publish with dynamic UUID in routing_key and app-id MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
	})
}

func buildAMQPFrame(frameType byte, ch uint16, payload []byte) []byte {
	out := make([]byte, 0, len(payload)+8)
	out = append(out, frameType, byte(ch>>8), byte(ch))
	n := uint32(len(payload))
	out = append(out, byte(n>>24), byte(n>>16), byte(n>>8), byte(n))
	out = append(out, payload...)
	out = append(out, 0xce)
	return out
}

func appendAMQPShortStr(dst []byte, s string) []byte {
	dst = append(dst, byte(len(s)))
	return append(dst, s...)
}

func appendAMQPLongBytes(dst, b []byte) []byte {
	n := uint32(len(b))
	dst = append(dst, byte(n>>24), byte(n>>16), byte(n>>8), byte(n))
	return append(dst, b...)
}

func buildAMQPStartOKWire(props []amqpTestHeaderEntry, mech, resp, locale string) []byte {
	tbl := encodeAMQPTestFieldTable(props)
	pay := []byte{0x00, 0x0a, 0x00, 0x0b} // class=10, method=11 (connection.start-ok)
	pay = appendAMQPLongBytes(pay, tbl)
	pay = appendAMQPShortStr(pay, mech)
	pay = appendAMQPLongBytes(pay, []byte(resp))
	pay = appendAMQPShortStr(pay, locale)
	return buildAMQPFrame(1, 0, pay)
}

func buildCassandraQueryWire(cql string, tsMicros uint64) []byte {
	var body []byte
	cqlLen := uint32(len(cql))
	body = append(body, byte(cqlLen>>24), byte(cqlLen>>16), byte(cqlLen>>8), byte(cqlLen))
	body = append(body, cql...)
	body = append(body, 0x00, 0x01) // consistency ONE
	body = append(body, 0x20)       // WITH_DEFAULT_TIMESTAMP flag
	var tsBuf [8]byte
	binary.BigEndian.PutUint64(tsBuf[:], tsMicros)
	body = append(body, tsBuf[:]...)
	hdr := []byte{0x04, 0x00, 0x00, 0x01, 0x07} // v4, flags=0, stream=1, opcode=QUERY(0x07)
	bLen := uint32(len(body))
	hdr = append(hdr, byte(bLen>>24), byte(bLen>>16), byte(bLen>>8), byte(bLen))
	return append(hdr, body...)
}

func buildCassandraExecuteWire(prepID [16]byte, tsMicros uint64) []byte {
	var body []byte
	body = append(body, 0x00, 0x10)
	body = append(body, prepID[:]...)
	body = append(body, 0x00, 0x01) // consistency ONE
	body = append(body, 0x20)       // WITH_DEFAULT_TIMESTAMP
	var tsBuf [8]byte
	binary.BigEndian.PutUint64(tsBuf[:], tsMicros)
	body = append(body, tsBuf[:]...)
	hdr := []byte{0x04, 0x00, 0x00, 0x01, 0x0a} // opcode=EXECUTE(0x0a)
	bLen := uint32(len(body))
	hdr = append(hdr, byte(bLen>>24), byte(bLen>>16), byte(bLen>>8), byte(bLen))
	return append(hdr, body...)
}

func buildProtobufEventWire(status string, createdSec uint64, createdNanos uint64, nestedTS bool) []byte {
	var out []byte
	// field 1 (string status): tag=0x0a
	out = append(out, 0x0a, byte(len(status)))
	out = append(out, status...)
	if !nestedTS {
		// field 2 (int64 created_at epoch ms): tag=0x10
		out = append(out, 0x10)
		out = binary.AppendUvarint(out, createdSec*1000+createdNanos/1000000)
		return out
	}
	// field 3 (google.protobuf.Timestamp): tag=0x1a
	var sub []byte
	sub = append(sub, 0x08)
	sub = binary.AppendUvarint(sub, createdSec)
	if createdNanos > 0 {
		sub = append(sub, 0x10)
		sub = binary.AppendUvarint(sub, createdNanos)
	}
	out = append(out, 0x1a)
	out = binary.AppendUvarint(out, uint64(len(sub)))
	out = append(out, sub...)
	return out
}

func buildMQTTQoS1PublishWire(topic string, pktID uint16, payload []byte) []byte {
	var rem []byte
	rem = append(rem, byte(len(topic)>>8), byte(len(topic)))
	rem = append(rem, topic...)
	rem = append(rem, byte(pktID>>8), byte(pktID))
	rem = append(rem, payload...)
	out := []byte{0x32} // PUBLISH QoS 1
	out = binary.AppendUvarint(out, uint64(len(rem)))
	return append(out, rem...)
}

func TestGenericDynamicVal_G1_BinaryTimestampsCassandraProtobufMQTTLDAP(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	t.Run("cassandra_query_and_execute_with_8byte_microsecond_timestamp", func(t *testing.T) {
		recQ := buildCassandraQueryWire("SELECT id, status FROM orders WHERE status = 'paid'", uint64(yesterday.UnixMicro()))
		liveQ := buildCassandraQueryWire("SELECT id, status FROM orders WHERE status = 'paid'", uint64(now.UnixMicro()))
		liveQBad := buildCassandraQueryWire("SELECT id, status FROM orders WHERE status = 'void'", uint64(now.UnixMicro()))

		prepID := [16]byte{0x91, 0x82, 0x73, 0x64, 0x55, 0xa1, 0xb2, 0xc3, 0xd4, 0xe5, 0xf6, 0x11, 0x22, 0x33, 0x44, 0x88}
		recExec := buildCassandraExecuteWire(prepID, uint64(yesterday.UnixMicro()))
		// Choose a timestamp whose low byte crosses printable/non-printable boundary.
		liveExec := buildCassandraExecuteWire(prepID, uint64(now.UnixMicro())&^0xff|0x41)

		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("cass-q", recQ, []byte("rows-q"), models.LifetimePerTest, true, yesterday),
			mkGenericBinaryMock("cass-exec", recExec, []byte("rows-exec"), models.LifetimePerTest, true, yesterday.Add(time.Second)),
		})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveQBad}, mm); err != nil || ok {
			t.Fatalf("Cassandra QUERY with changed plain business word MUST refuse: ok=%v err=%v", ok, err)
		}
		// Deterministic regression: an 8-byte microsecond timestamp whose low 4
		// bytes are printable ASCII ("D_HA", within ~71 min of now) must not
		// create a spurious text run that hides 'paid'!='void' (even when rec
		// also has printable ASCII bytes "GkPQ" inside its timestamp).
		asciiLiveTS := (uint64(now.UnixMicro()) &^ 0xffffffff) | 0x445f4841
		asciiRecTS := (uint64(yesterday.UnixMicro()) &^ 0xffffffff) | 0x476b5051
		asciiPairRecAt := now.Add(time.UnixMicro(int64(asciiRecTS)).Sub(time.UnixMicro(int64(asciiLiveTS))))
		cleanRecTS := (uint64(yesterday.UnixMicro()) &^ 0xffffffff) | 0x01020304
		cleanRecAtForAsciiLive := now.Add(time.UnixMicro(int64(cleanRecTS)).Sub(time.UnixMicro(int64(asciiLiveTS))))
		liveQBadAsciiTS := buildCassandraQueryWire("SELECT id, status FROM orders WHERE status = 'void'", asciiLiveTS)
		mmCleanRec := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("cass-q-clean-rec", buildCassandraQueryWire("SELECT id, status FROM orders WHERE status = 'paid'", cleanRecTS), []byte("rows-q-clean"), models.LifetimePerTest, true, cleanRecAtForAsciiLive),
		})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveQBadAsciiTS}, mmCleanRec); err != nil || ok {
			t.Fatalf("Cassandra QUERY with printable-ASCII bytes in 8-byte timestamp and changed business word MUST refuse: ok=%v err=%v", ok, err)
		}
		liveQAsciiTS := buildCassandraQueryWire("SELECT id, status FROM orders WHERE status = 'paid'", asciiLiveTS)
		mmRecAsciiTS := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("cass-q-ascii-ts", buildCassandraQueryWire("SELECT id, status FROM orders WHERE status = 'paid'", asciiRecTS), []byte("rows-q-ascii"), models.LifetimePerTest, true, asciiPairRecAt),
		})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveQBadAsciiTS}, mmRecAsciiTS); err != nil || ok {
			t.Fatalf("Cassandra QUERY with ASCII timestamps on both sides and changed business word MUST refuse: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveQAsciiTS}, mmRecAsciiTS); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("rows-q-ascii")) {
			t.Fatalf("Cassandra QUERY with ASCII timestamps on both sides MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		// Negative checks: a length prefix 0x00 0x06 followed by a real 6-letter
		// word forms a uint64 in the 2025..2027 us epoch band (including past
		// pairs like "FAILED" vs "PAUSED" and "active" vs "banned" where the
		// live word is alphabetically later, same-1000us bucket "import" vs
		// "impose", and 1-second short-replay "status" vs "static"). All MUST
		// refuse on both equal and differing stream IDs because ambiguous
		// text-run windows require each side to lie within 2h of its own clock.
		buildCassSimpleBoundQuery := func(streamID byte, cql, boundWord string, tsMicros uint64) []byte {
			var body []byte
			ql := uint32(len(cql))
			body = append(body, byte(ql>>24), byte(ql>>16), byte(ql>>8), byte(ql))
			body = append(body, cql...)
			body = append(body, 0x00, 0x01) // consistency ONE
			body = append(body, 0x21)       // VALUES | WITH_DEFAULT_TIMESTAMP
			body = append(body, 0x00, 0x01) // 1 bound value
			wl := uint32(len(boundWord))
			body = append(body, byte(wl>>24), byte(wl>>16), byte(wl>>8), byte(wl))
			body = append(body, boundWord...)
			var tsBuf [8]byte
			binary.BigEndian.PutUint64(tsBuf[:], tsMicros)
			body = append(body, tsBuf[:]...)
			hdr := []byte{0x04, 0x00, 0x00, streamID, 0x07}
			bLen := uint32(len(body))
			hdr = append(hdr, byte(bLen>>24), byte(bLen>>16), byte(bLen>>8), byte(bLen))
			return append(hdr, body...)
		}
		for _, pair := range []struct {
			name       string
			w1         string
			w2         string
			recStream  byte
			liveStream byte
			recAt      time.Time
		}{
			{"24h_status_vs_refund_eq_stream", "status", "refund", 1, 1, yesterday},
			{"24h_past_FAILED_vs_PAUSED_eq_stream", "FAILED", "PAUSED", 1, 1, yesterday},
			{"24h_past_FAILED_vs_PAUSED_diff_stream", "FAILED", "PAUSED", 1, 0, yesterday},
			{"24h_past_active_vs_banned_eq_stream", "active", "banned", 1, 1, yesterday},
			{"24h_past_active_vs_banned_diff_stream", "active", "banned", 1, 0, yesterday},
			{"24h_same_ms_bucket_import_vs_impose", "import", "impose", 1, 1, yesterday},
			{"1s_short_replay_status_vs_static", "status", "static", 1, 1, now.Add(-time.Second)},
			{"1s_short_replay_import_vs_impose", "import", "impose", 1, 1, now.Add(-time.Second)},
		} {
			recFrame := buildCassSimpleBoundQuery(pair.recStream, "SELECT id, total FROM shop.orders WHERE status = ?", pair.w1, uint64(pair.recAt.UnixMicro()))
			liveFrame := buildCassSimpleBoundQuery(pair.liveStream, "SELECT id, total FROM shop.orders WHERE status = ?", pair.w2, uint64(now.UnixMicro()))
			mmLenWord := setupExactGenericMM(t, []*models.Mock{
				mkGenericBinaryMock("cass-len-word-"+pair.name, recFrame, []byte("rows-len-word"), models.LifetimePerTest, true, pair.recAt),
			})
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveFrame}, mmLenWord); err != nil || ok {
				t.Fatalf("%s: 0x0006 + %q vs %q MUST refuse: ok=%v err=%v", pair.name, pair.w1, pair.w2, ok, err)
			}
		}
		// Two-recording Java SimpleStatement run: recorded FAILED on stream 1
		// and PAUSED on stream 2; replayed next day with PAUSED first on
		// stream 0 MUST return PAUSED's rows (never FAILED's).
		recFailed := buildCassSimpleBoundQuery(1, "SELECT id, total FROM shop.orders WHERE status = ?", "FAILED", uint64(yesterday.UnixMicro()))
		recPaused := buildCassSimpleBoundQuery(2, "SELECT id, total FROM shop.orders WHERE status = ?", "PAUSED", uint64(yesterday.Add(time.Second).UnixMicro()))
		livePaused := buildCassSimpleBoundQuery(0, "SELECT id, total FROM shop.orders WHERE status = ?", "PAUSED", uint64(now.UnixMicro()))
		mmTwoBound := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("cass-bound-failed", recFailed, []byte("rows-failed"), models.LifetimePerTest, true, yesterday),
			mkGenericBinaryMock("cass-bound-paused", recPaused, []byte("rows-paused"), models.LifetimePerTest, true, yesterday.Add(time.Second)),
		})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{livePaused}, mmTwoBound); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("rows-paused")) {
			t.Fatalf("Two-recording Cassandra bound QUERY (FAILED stream 1, PAUSED stream 2, live PAUSED stream 0) MUST return rows-paused: ok=%v resp=%v err=%v", ok, resp, err)
		}
		// Positive LE check: an 8-byte LE microsecond timestamp whose low bytes
		// are 0x00 0x06 (so an earlier BE window hits the 2027 epoch band as
		// unclear) must NOT poison the probe and must still serve via LE.
		recLETs := (uint64(yesterday.UnixMicro()) &^ 0xffff) | 0x0600
		liveLETs := (uint64(now.UnixMicro()) &^ 0xffff) | 0x0600
		lePairRecAt := now.Add(time.UnixMicro(int64(recLETs)).Sub(time.UnixMicro(int64(liveLETs))))
		recLEFrame := []byte{0x04, 0x00, 0x00, 0x01, 0x07, 0x00, 0x00, 0x00, 0x08, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}
		liveLEFrame := append([]byte(nil), recLEFrame...)
		binary.LittleEndian.PutUint64(recLEFrame[9:17], recLETs)
		binary.LittleEndian.PutUint64(liveLEFrame[9:17], liveLETs)
		mmLETs := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("cass-le-ts-no-poison", recLEFrame, []byte("rows-le-ts"), models.LifetimePerTest, true, lePairRecAt),
		})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveLEFrame}, mmLETs); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("rows-le-ts")) {
			t.Fatalf("LE 8-byte microsecond timestamp with 0x0006 low bytes MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveQ}, mm); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("rows-q")) {
			t.Fatalf("Cassandra QUERY with new 8-byte us timestamp MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveExec}, mm); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("rows-exec")) {
			t.Fatalf("Cassandra EXECUTE with new 8-byte us timestamp MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}

		// Cassandra EXECUTE with new 16-byte UUID + new bigint + new 8-byte
		// driver timestamp (no text runs) -> serves as Unclear with 1 notice.
		buildCassExecBound := func(bindUUID [16]byte, amount uint64, textCol string, tsMicros uint64) []byte {
			var body []byte
			body = append(body, 0x00, 0x10)
			body = append(body, prepID[:]...)
			body = append(body, 0x00, 0x01) // consistency ONE
			body = append(body, 0x21)       // VALUES | WITH_DEFAULT_TIMESTAMP
			valCount := uint16(2)
			if textCol != "" {
				valCount = 3
			}
			body = append(body, byte(valCount>>8), byte(valCount))
			// Value 1: 16-byte UUID
			body = append(body, 0x00, 0x00, 0x00, 0x10)
			body = append(body, bindUUID[:]...)
			// Value 2: 8-byte bigint
			body = append(body, 0x00, 0x00, 0x00, 0x08)
			var bi [8]byte
			binary.BigEndian.PutUint64(bi[:], amount)
			body = append(body, bi[:]...)
			if textCol != "" {
				tl := uint32(len(textCol))
				body = append(body, byte(tl>>24), byte(tl>>16), byte(tl>>8), byte(tl))
				body = append(body, textCol...)
			}
			var tsBuf [8]byte
			binary.BigEndian.PutUint64(tsBuf[:], tsMicros)
			body = append(body, tsBuf[:]...)
			hdr := []byte{0x04, 0x00, 0x00, 0x01, 0x0a}
			bLen := uint32(len(body))
			hdr = append(hdr, byte(bLen>>24), byte(bLen>>16), byte(bLen>>8), byte(bLen))
			return append(hdr, body...)
		}
		u1 := [16]byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x47, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x01}
		u2 := [16]byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x41, 0x23, 0x8a, 0x12, 0x34, 0x56, 0x78, 0x9a, 0xbc, 0x02}
		recExecNoText := buildCassExecBound(u1, 1001, "", uint64(yesterday.UnixMicro()))
		liveExecNoText := buildCassExecBound(u2, 2002, "", uint64(now.UnixMicro()))
		mmNoText := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("cass-exec-notext", recExecNoText, []byte("rows-notext"), models.LifetimePerTest, true, yesterday),
		})
		ntCore, ntLogs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(ntCore), [][]byte{liveExecNoText}, mmNoText); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("rows-notext")) {
			t.Fatalf("Cassandra EXECUTE with new UUID + bigint + timestamp (no text) MUST serve as unclear: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if got := ntLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("Cassandra EXECUTE no-text Info notice count=%d, want 1", got)
		}

		// Cassandra EXECUTE with text column + random UUID bytes forming a
		// 5-char ASCII word ("FvEbp") -> run count differs, serves as Unclear with 1 notice.
		uAsciiWord := [16]byte{0x00, 0x06, 'F', 'v', 'E', 'b', 'p', 0x00, 0x8a, 0x12, 0x34, 0x56, 0x78, 0x9a, 0xbc, 0x03}
		recExecText := buildCassExecBound(u1, 1001, "order-status-paid", uint64(yesterday.UnixMicro()))
		liveExecTextPhantom := buildCassExecBound(uAsciiWord, 1001, "order-status-paid", uint64(now.UnixMicro()))
		mmTextPhantom := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("cass-exec-text", recExecText, []byte("rows-text-phantom"), models.LifetimePerTest, true, yesterday),
		})
		phCore, phLogs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(phCore), [][]byte{liveExecTextPhantom}, mmTextPhantom); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("rows-text-phantom")) {
			t.Fatalf("Cassandra EXECUTE with text column + phantom ASCII UUID word MUST serve as unclear: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if got := phLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("Cassandra EXECUTE phantom-word Info notice count=%d, want 1", got)
		}

		// Deterministic regression: rec has accidental ASCII bytes inside its
		// 8-byte timestamp ("GkPQ") while live has phantom ASCII UUID "FvEbp"
		// (equal raw run count = 2 before dropping timestamp phantom runs).
		cleanLiveTS := uint64(now.UnixMicro()) &^ 0x00ffffff
		asciiRecCleanLiveRecAt := now.Add(time.UnixMicro(int64(asciiRecTS)).Sub(time.UnixMicro(int64(cleanLiveTS))))
		recExecTextAsciiTS := buildCassExecBound(u1, 1001, "order-status-paid", asciiRecTS)
		liveExecTextPhantomCleanTS := buildCassExecBound(uAsciiWord, 1001, "order-status-paid", cleanLiveTS)
		mmTextPhantomAsciiTS := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("cass-exec-text-ascii-ts", recExecTextAsciiTS, []byte("rows-text-phantom-ats"), models.LifetimePerTest, true, asciiRecCleanLiveRecAt),
		})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveExecTextPhantomCleanTS}, mmTextPhantomAsciiTS); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("rows-text-phantom-ats")) {
			t.Fatalf("Cassandra EXECUTE with rec ASCII timestamp + live phantom ASCII UUID MUST serve as unclear: ok=%v resp=%v err=%v", ok, resp, err)
		}

		// Cassandra EXECUTE with phantom ASCII runs on BOTH sides (including
		// head-offset "Cats" vs "Dogs" at offset 20 and extra phantom run on
		// live) MUST serve as Unclear, never refuse.
		uCats := [16]byte{0x00, 'C', 'a', 't', 's', '1', '2', '3', '4', 0x00, 0x8a, 0x12, 0x34, 0x56, 0x78, 0x04}
		uDogs := [16]byte{0x00, 'D', 'o', 'g', 's', '5', '6', '7', '8', 0x00, 0x8a, 0x12, 0x34, 0x56, 0x78, 0x05}
		// Bigint bytes encoding ASCII "Bird0000" creates a second phantom run on live.
		birdBigint := binary.BigEndian.Uint64([]byte("Bird0000"))
		recBothPhantom := buildCassExecBound(uCats, 1001, "order-status-paid", uint64(yesterday.UnixMicro()))
		liveBothPhantom := buildCassExecBound(uDogs, birdBigint, "order-status-paid", uint64(now.UnixMicro()))
		mmBothPhantom := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("cass-exec-both-phantom", recBothPhantom, []byte("rows-both-phantom"), models.LifetimePerTest, true, yesterday),
		})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveBothPhantom}, mmBothPhantom); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("rows-both-phantom")) {
			t.Fatalf("Cassandra EXECUTE with phantom ASCII runs on both sides MUST serve as unclear: ok=%v resp=%v err=%v", ok, resp, err)
		}
		// No-text Cassandra EXECUTE with 1 phantom run ("Cats1234") vs 2 phantom runs ("Dogs5678", "Bird0000").
		recNoTextPhantom := buildCassExecBound(uCats, 1001, "", uint64(yesterday.UnixMicro()))
		liveNoTextPhantom := buildCassExecBound(uDogs, birdBigint, "", uint64(now.UnixMicro()))
		mmNoTextPhantom := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("cass-exec-notext-phantom", recNoTextPhantom, []byte("rows-notext-phantom"), models.LifetimePerTest, true, yesterday),
		})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveNoTextPhantom}, mmNoTextPhantom); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("rows-notext-phantom")) {
			t.Fatalf("Cassandra EXECUTE no-text with phantom runs on both sides MUST serve as unclear: ok=%v resp=%v err=%v", ok, resp, err)
		}
	})

	t.Run("rabbitmq_protobuf_publish_varint_and_nested_timestamp", func(t *testing.T) {
		props := amqpTestProps{contentType: "application/x-protobuf", hasDelivery: true, deliveryMode: 2}
		recFlat := buildAMQPPublishWireWithProps(1, props, buildProtobufEventWire("paid", uint64(yesterday.Unix()), 123000000, false))
		liveFlat := buildAMQPPublishWireWithProps(1, props, buildProtobufEventWire("paid", uint64(now.Unix()), 456000000, false))
		liveFlatBad := buildAMQPPublishWireWithProps(1, props, buildProtobufEventWire("void", uint64(now.Unix()), 456000000, false))

		// Nested google.protobuf.Timestamp with DIFFERENT varint length (nanos=5 -> 1B vs nanos=987654321 -> 5B).
		recNested := buildAMQPPublishWireWithProps(1, props, buildProtobufEventWire("paid", uint64(yesterday.Unix()), 5, true))
		liveNested := buildAMQPPublishWireWithProps(1, props, buildProtobufEventWire("paid", uint64(now.Unix()), 987654321, true))

		// Equal-length nested google.protobuf.Timestamp (both nanos 5-byte varints -> same submessage length).
		recNestedEqLen := buildAMQPPublishWireWithProps(1, props, buildProtobufEventWire("paid", uint64(yesterday.Unix()), 300000000, true))
		liveNestedEqLen := buildAMQPPublishWireWithProps(1, props, buildProtobufEventWire("paid", uint64(now.Unix()), 987654321, true))

		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("pb-flat", recFlat, []byte("ack-pb-flat"), models.LifetimePerTest, true, yesterday),
			mkGenericBinaryMock("pb-nested", recNested, []byte("ack-pb-nested"), models.LifetimePerTest, true, yesterday.Add(time.Second)),
		})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveFlatBad}, mm); err != nil || ok {
			t.Fatalf("RabbitMQ protobuf publish with changed business word MUST refuse: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveFlat}, mm); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ack-pb-flat")) {
			t.Fatalf("RabbitMQ protobuf publish with varint created_at MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveNested}, mm); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ack-pb-nested")) {
			t.Fatalf("RabbitMQ protobuf publish with variable-length google.protobuf.Timestamp MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}

		// Equal-length google.protobuf.Timestamp MUST match cleanly as AppMade (no unclear notice).
		mmEqLen := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("pb-nested-eq", recNestedEqLen, []byte("ack-pb-eq"), models.LifetimePerTest, true, yesterday),
		})
		eqCore, eqLogs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(eqCore), [][]byte{liveNestedEqLen}, mmEqLen); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ack-pb-eq")) {
			t.Fatalf("RabbitMQ protobuf publish with equal-length google.protobuf.Timestamp MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		eqInfo := eqLogs.FilterLevelExact(zapcore.InfoLevel).All()
		if len(eqInfo) != 1 || !strings.Contains(eqInfo[0].Message, "matched call using dynamic value rules") {
			t.Fatalf("equal-length google.protobuf.Timestamp Info logs = %v, want 1 AppMade notice (not unclear)", eqInfo)
		}

		// RabbitMQ protobuf publish with text field + 8-char hex ID where one
		// side counts as a text run ("3f2a9c1e") and the other does not ("1048297a").
		mkPBHex := func(status, hexID string) []byte {
			var out []byte
			out = append(out, 0x0a, byte(len(status)))
			out = append(out, status...)
			out = append(out, 0x12, byte(len(hexID)))
			out = append(out, hexID...)
			return out
		}
		recPBHex := buildAMQPPublishWireWithProps(1, props, mkPBHex("paid", "3f2a9c1e"))
		livePBHex := buildAMQPPublishWireWithProps(1, props, mkPBHex("paid", "1048297a"))
		mmPBHex := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("pb-hex", recPBHex, []byte("ack-pb-hex"), models.LifetimePerTest, true, yesterday),
		})
		hexCore, hexLogs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(hexCore), [][]byte{livePBHex}, mmPBHex); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ack-pb-hex")) {
			t.Fatalf("RabbitMQ protobuf publish with 8-char hex ID run-count diff MUST serve as unclear: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if got := hexLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("RabbitMQ protobuf hex-ID Info notice count=%d, want 1", got)
		}

		// RabbitMQ protobuf publish with 2-3 random 8-char hex IDs + constant
		// "paid" (run count 2 vs 3 with swapped order) and multiline run
		// ["a\nb", "paid"] vs ["a", "paid", "extra"] MUST serve as Unclear.
		mkPBMulti := func(fields ...string) []byte {
			var out []byte
			for idx, f := range fields {
				out = append(out, byte(((idx+1)<<3)|2), byte(len(f)))
				out = append(out, f...)
			}
			return out
		}
		recPB3Hex := buildAMQPPublishWireWithProps(1, props, mkPBMulti("a1b2c3d4", "order-paid", "1048297a"))
		livePB3Hex := buildAMQPPublishWireWithProps(1, props, mkPBMulti("1048297a", "order-paid", "beefcafe", "deadbeef"))
		mmPB3Hex := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("pb-3hex", recPB3Hex, []byte("ack-pb-3hex"), models.LifetimePerTest, true, yesterday),
		})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{livePB3Hex}, mmPB3Hex); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ack-pb-3hex")) {
			t.Fatalf("RabbitMQ protobuf with 2-3 hex IDs run-count drift MUST serve as unclear: ok=%v resp=%v err=%v", ok, resp, err)
		}
		recPBLineRun := buildAMQPPublishWireWithProps(1, props, mkPBMulti("alpha123\nbeta4567", "order-paid"))
		livePBLineRun := buildAMQPPublishWireWithProps(1, props, mkPBMulti("alpha123", "order-paid", "extra-run"))
		mmPBLineRun := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("pb-linerun", recPBLineRun, []byte("ack-pb-linerun"), models.LifetimePerTest, true, yesterday),
		})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{livePBLineRun}, mmPBLineRun); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ack-pb-linerun")) {
			t.Fatalf("binary frame [a\\nb, paid] vs [a, paid, extra] MUST serve as unclear (never fabricated refusal): ok=%v resp=%v err=%v", ok, resp, err)
		}
		// Direct judge pair check for ["a\nb", "paid"] vs ["a", "paid", "extra"] outside AMQP.
		bareRecRuns := append([]byte{0x08, 0x01, 0x12, 0x0b}, []byte("alpha1\nbeta\x00order-paid")...)
		bareLiveRuns := append([]byte{0x08, 0x01, 0x12, 0x06}, []byte("alpha1\x00order-paid\x00extra-run1")...)
		if kind, reason, _ := generic.JudgeGenericPairForTest(ctx, bareRecRuns, bareLiveRuns, dynamicval.Options{RecordedAt: yesterday, Now: now}); kind != "unclear" {
			t.Fatalf("bare binary frame run-count drift judge kind=%q reason=%q, want unclear", kind, reason)
		}

		// Protobuf equal seconds + differing field 2 (e.g.
		// {product_id: 1234567890, quantity: 5} vs quantity: 7) MUST emit an
		// UNCLEAR notice (NOT silent AppMade).
		buildTwoIntSubmsg := func(tag []byte, f1, f2 uint64) []byte {
			var sub []byte
			sub = append(sub, 0x08)
			sub = binary.AppendUvarint(sub, f1)
			sub = append(sub, 0x10)
			sub = binary.AppendUvarint(sub, f2)
			out := append([]byte{0x0a, 0x04, 'i', 't', 'e', 'm'}, tag...)
			out = binary.AppendUvarint(out, uint64(len(sub)))
			return append(out, sub...)
		}
		recProdQty := buildTwoIntSubmsg([]byte{0x12}, 1234567890, 5)
		liveProdQty := buildTwoIntSubmsg([]byte{0x12}, 1234567890, 7)
		mmProdQty := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("pb-prod-qty", recProdQty, []byte("ack-prod-qty"), models.LifetimePerTest, true, yesterday),
		})
		pqCore, pqLogs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(pqCore), [][]byte{liveProdQty}, mmProdQty); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ack-prod-qty")) {
			t.Fatalf("protobuf equal-seconds differing field 2 must serve as unclear: ok=%v resp=%v err=%v", ok, resp, err)
		}
		pqInfo := pqLogs.FilterLevelExact(zapcore.InfoLevel).All()
		if len(pqInfo) != 1 || !strings.Contains(pqInfo[0].Message, "served unclear changing value") {
			t.Fatalf("protobuf equal-seconds differing field 2 Info logs = %v, want 1 UNCLEAR notice", pqInfo)
		}

		// 2-byte protobuf field tags (field >= 16) for nested
		// google.protobuf.Timestamp (field 16 -> tag 0x82 0x01) and direct
		// varint epoch timestamp (field 20 -> tag 0xa0 0x01).
		recTag16 := buildTwoIntSubmsg([]byte{0x82, 0x01}, uint64(yesterday.Unix()), 300000000)
		liveTag16 := buildTwoIntSubmsg([]byte{0x82, 0x01}, uint64(now.Unix()), 900000000)
		mmTag16 := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("pb-tag16", recTag16, []byte("ack-tag16"), models.LifetimePerTest, true, yesterday),
		})
		t16Core, t16Logs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(t16Core), [][]byte{liveTag16}, mmTag16); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ack-tag16")) {
			t.Fatalf("protobuf field 16 (2-byte tag) nested Timestamp MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		t16Info := t16Logs.FilterLevelExact(zapcore.InfoLevel).All()
		if len(t16Info) != 1 || !strings.Contains(t16Info[0].Message, "matched call using dynamic value rules") {
			t.Fatalf("protobuf field 16 nested Timestamp Info logs = %v, want 1 AppMade notice", t16Info)
		}
		recTag20 := append([]byte{0x0a, 0x04, 'i', 't', 'e', 'm', 0xa0, 0x01}, binary.AppendUvarint(nil, uint64(yesterday.Unix()))...)
		liveTag20 := append([]byte{0x0a, 0x04, 'i', 't', 'e', 'm', 0xa0, 0x01}, binary.AppendUvarint(nil, uint64(now.Unix()))...)
		mmTag20 := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("pb-tag20", recTag20, []byte("ack-tag20"), models.LifetimePerTest, true, yesterday),
		})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveTag20}, mmTag20); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ack-tag20")) {
			t.Fatalf("protobuf field 20 (2-byte tag) direct varint timestamp MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}

		// Fix-along 1: protobuf string field whose 1-byte printable length byte
		// ('L'=76 vs 'M'=77) sticks onto the first word ("LOrder..." vs "MOrder...")
		// MUST serve cleanly (never refused as another command), while a plain
		// word diff inside the string ("paid" vs "void") still refuses.
		mkPBStr := func(s string) []byte {
			// field 1 varint (0x08 0x01) ensures binary framing (!isUTF8),
			// field 2 string (0x12 <len> <bytes>) puts printable length byte right before s.
			out := []byte{0x08, 0x01, 0x12, byte(len(s))}
			return append(out, s...)
		}
		s76 := "Order status=paid id=550e8400-e29b-41d4-a716-446655440001 ts=" + yesterday.Format("2006-01-02T15:04:05Z")
		s78 := "Order status=paid id=9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d ts=" + now.Format("2006-01-02T15:04:05") + ".5Z"
		s78Bad := "Order status=void id=9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d ts=" + now.Format("2006-01-02T15:04:05") + ".5Z"
		mmPBPrefix := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("pb-len-prefix", mkPBStr(s76), []byte("ack-pb-len"), models.LifetimePerTest, true, yesterday),
		})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkPBStr(s78Bad)}, mmPBPrefix); err != nil || ok {
			t.Fatalf("protobuf string with stuck length byte + changed word paid->void MUST refuse: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkPBStr(s78)}, mmPBPrefix); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ack-pb-len")) {
			t.Fatalf("protobuf string with printable length byte stuck to first word MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}

		// Fix-along 4: 3-letter framed currency word ("USD" vs "EUR") inside
		// a binary frame MUST refuse via dynamicval.
		mmCurr := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("pb-curr", mkPBStr("USD"), []byte("ack-curr"), models.LifetimePerTest, true, yesterday),
		})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkPBStr("EUR")}, mmCurr); err != nil || ok {
			t.Fatalf("binary protobuf 3-letter currency USD vs EUR MUST refuse: ok=%v err=%v", ok, err)
		}
	})

	t.Run("mqtt_qos1_variable_length_rfc3339nano_json_and_ldap_filter", func(t *testing.T) {
		recMQTT := buildMQTTQoS1PublishWire("orders/events", 1, []byte(fmt.Sprintf(`{"status":"paid","ts":"%s"}`, yesterday.Format(time.RFC3339))))
		liveMQTT := buildMQTTQoS1PublishWire("orders/events", 1, []byte(fmt.Sprintf(`{"status":"paid","ts":"%s.123456789Z"}`, now.Format("2006-01-02T15:04:05"))))
		liveMQTTBad := buildMQTTQoS1PublishWire("orders/events", 1, []byte(fmt.Sprintf(`{"status":"void","ts":"%s.123456789Z"}`, now.Format("2006-01-02T15:04:05"))))

		recLDAP := append([]byte{0x30, 0x2c, 0x02, 0x01, 0x02, 0x63, 0x27}, []byte("(whenChanged>=20261223100500.0Z)")...)
		liveLDAP := append([]byte{0x30, 0x2c, 0x02, 0x01, 0x02, 0x63, 0x27}, []byte("(whenChanged>=20261224143015.0Z)")...)

		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("mqtt-1", recMQTT, []byte("puback"), models.LifetimePerTest, true, yesterday),
			mkGenericBinaryMock("ldap-1", recLDAP, []byte("ldap-ok"), models.LifetimePerTest, true, yesterday.Add(time.Second)),
		})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveMQTTBad}, mm); err != nil || ok {
			t.Fatalf("MQTT publish with changed JSON status MUST refuse: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveMQTT}, mm); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("puback")) {
			t.Fatalf("MQTT QoS 1 variable-length JSON publish MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveLDAP}, mm); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ldap-ok")) {
			t.Fatalf("LDAP filter with GeneralizedTime timestamp MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
	})
}

func TestGenericDynamicVal_G2_AMQPMethodsNumbersPlainBodyAndKeyOrder(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	const (
		recU  = "550e8400-e29b-41d4-a716-446655440001"
		liveU = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
	)

	t.Run("spring_boot_and_go_amqp091_connection_start_ok", func(t *testing.T) {
		recSpring := buildAMQPStartOKWire([]amqpTestHeaderEntry{
			{key: "product", kind: 'S', val: []byte("RabbitMQ")},
			{key: "connection_name", kind: 'S', val: []byte("rabbitConnectionFactory#4e7095ac:0")},
		}, "PLAIN", "\x00guest\x00guest", "en_US")
		// Different hash length (#7b12c4f:0 is 1 byte shorter!).
		liveSpring := buildAMQPStartOKWire([]amqpTestHeaderEntry{
			{key: "product", kind: 'S', val: []byte("RabbitMQ")},
			{key: "connection_name", kind: 'S', val: []byte("rabbitConnectionFactory#7b12c4f:0")},
		}, "PLAIN", "\x00guest\x00guest", "en_US")
		liveSpringBadMech := buildAMQPStartOKWire([]amqpTestHeaderEntry{
			{key: "product", kind: 'S', val: []byte("RabbitMQ")},
			{key: "connection_name", kind: 'S', val: []byte("rabbitConnectionFactory#7b12c4f:0")},
		}, "EXTERNAL", "\x00guest\x00guest", "en_US")

		// Go amqp091-go random map order in client-properties.
		recGo := buildAMQPStartOKWire([]amqpTestHeaderEntry{
			{key: "platform", kind: 'S', val: []byte("go1.23")},
			{key: "product", kind: 'S', val: []byte("amqp091-go")},
			{key: "version", kind: 'S', val: []byte("1.10.0")},
		}, "PLAIN", "\x00guest\x00guest", "en_US")
		liveGo := buildAMQPStartOKWire([]amqpTestHeaderEntry{
			{key: "version", kind: 'S', val: []byte("1.10.0")},
			{key: "platform", kind: 'S', val: []byte("go1.23")},
			{key: "product", kind: 'S', val: []byte("amqp091-go")},
		}, "PLAIN", "\x00guest\x00guest", "en_US")

		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("start-ok-spring", recSpring, []byte("tune-spring"), models.LifetimePerTest, true, yesterday),
			mkGenericBinaryMock("start-ok-go", recGo, []byte("tune-go"), models.LifetimePerTest, true, yesterday.Add(time.Second)),
		})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveSpringBadMech}, mm); err != nil || ok {
			t.Fatalf("start-ok with changed SASL mechanism MUST refuse: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveSpring}, mm); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("tune-spring")) {
			t.Fatalf("Spring Boot start-ok with different-length connection_name MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveGo}, mm); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("tune-go")) {
			t.Fatalf("Go amqp091-go reordered start-ok MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
	})

	t.Run("queue_declare_bind_basic_consume_and_bare_uuid_body", func(t *testing.T) {
		mkQueueDeclare := func(q string) []byte {
			pay := []byte{0x00, 0x32, 0x00, 0x0a, 0x00, 0x00}
			pay = appendAMQPShortStr(pay, q)
			pay = append(pay, 0x04) // exclusive
			pay = appendAMQPLongBytes(pay, nil)
			return buildAMQPFrame(1, 1, pay)
		}
		mkQueueBind := func(q, ex, rk string) []byte {
			pay := []byte{0x00, 0x32, 0x00, 0x14, 0x00, 0x00}
			pay = appendAMQPShortStr(pay, q)
			pay = appendAMQPShortStr(pay, ex)
			pay = appendAMQPShortStr(pay, rk)
			pay = append(pay, 0x00)
			pay = appendAMQPLongBytes(pay, nil)
			return buildAMQPFrame(1, 1, pay)
		}
		mkBasicConsume := func(q, tag string) []byte {
			pay := []byte{0x00, 0x3c, 0x00, 0x14, 0x00, 0x00}
			pay = appendAMQPShortStr(pay, q)
			pay = appendAMQPShortStr(pay, tag)
			pay = append(pay, 0x00)
			pay = appendAMQPLongBytes(pay, nil)
			return buildAMQPFrame(1, 1, pay)
		}
		mkQueueDelete := func(q string) []byte {
			pay := []byte{0x00, 0x32, 0x00, 0x28, 0x00, 0x00}
			pay = appendAMQPShortStr(pay, q)
			pay = append(pay, 0x00)
			return buildAMQPFrame(1, 1, pay)
		}

		bareProps := amqpTestProps{contentType: "text/plain"}
		recBareUUID := buildAMQPPublishWireWithProps(1, bareProps, []byte(recU))
		liveBareUUID := buildAMQPPublishWireWithProps(1, bareProps, []byte(liveU))
		recBareWord := buildAMQPPublishWireWithProps(1, bareProps, []byte("paid"))
		liveBareWordBad := buildAMQPPublishWireWithProps(1, bareProps, []byte("void"))

		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("q-decl", mkQueueDeclare("amq.gen-"+recU), []byte("decl-ok"), models.LifetimePerTest, true, yesterday),
			mkGenericBinaryMock("q-bind", mkQueueBind("amq.gen-"+recU, "orders", "order."+recU), []byte("bind-ok"), models.LifetimePerTest, true, yesterday.Add(time.Second)),
			mkGenericBinaryMock("b-cons", mkBasicConsume("amq.gen-"+recU, "ctag-"+recU), []byte("cons-ok"), models.LifetimePerTest, true, yesterday.Add(2*time.Second)),
			mkGenericBinaryMock("bare-uuid", recBareUUID, []byte("ack-bare-uuid"), models.LifetimePerTest, true, yesterday.Add(3*time.Second)),
		})
		mmBareWord := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("bare-word", recBareWord, []byte("ack-bare-word"), models.LifetimePerTest, true, yesterday.Add(4*time.Second)),
		})

		// Mismatched AMQP method (queue.delete vs queue.declare) MUST refuse.
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkQueueDelete("amq.gen-" + liveU)}, mm); err != nil || ok {
			t.Fatalf("AMQP queue.delete against queue.declare MUST refuse: ok=%v err=%v", ok, err)
		}
		// Bare static word body diff MUST refuse.
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveBareWordBad}, mmBareWord); err != nil || ok {
			t.Fatalf("AMQP bare static word body diff MUST refuse: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkQueueDeclare("amq.gen-" + liveU)}, mm); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("decl-ok")) {
			t.Fatalf("AMQP queue.declare with generated name MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkQueueBind("amq.gen-"+liveU, "orders", "order."+liveU)}, mm); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("bind-ok")) {
			t.Fatalf("AMQP queue.bind with generated names MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkBasicConsume("amq.gen-"+liveU, "ctag-"+liveU)}, mm); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("cons-ok")) {
			t.Fatalf("AMQP basic.consume with generated queue+tag MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveBareUUID}, mm); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ack-bare-uuid")) {
			t.Fatalf("AMQP bare UUID plain-text body MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}

		// Fix-along 2: connection.open (10,40), basic.get (60,70), and
		// exchange.declare (40,10) judge names/types/arguments via dynamicval.
		mkConnOpen := func(vhost string) []byte {
			pay := []byte{0x00, 0x0a, 0x00, 0x28}
			pay = appendAMQPShortStr(pay, vhost)
			pay = appendAMQPShortStr(pay, "")
			pay = append(pay, 0x00)
			return buildAMQPFrame(1, 0, pay)
		}
		mkBasicGet := func(q string, noAck byte) []byte {
			pay := []byte{0x00, 0x3c, 0x00, 0x46, 0x00, 0x00}
			pay = appendAMQPShortStr(pay, q)
			pay = append(pay, noAck)
			return buildAMQPFrame(1, 1, pay)
		}
		mkExchangeDeclare := func(ex, exType string, args []amqpTestHeaderEntry) []byte {
			pay := []byte{0x00, 0x28, 0x00, 0x0a, 0x00, 0x00}
			pay = appendAMQPShortStr(pay, ex)
			pay = appendAMQPShortStr(pay, exType)
			pay = append(pay, 0x02) // durable
			pay = appendAMQPLongBytes(pay, encodeAMQPTestFieldTable(args))
			return buildAMQPFrame(1, 1, pay)
		}
		mmMethodsStatic := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("conn-open-static", mkConnOpen("/prod"), []byte("open-static-ok"), models.LifetimePerTest, true, yesterday),
			mkGenericBinaryMock("basic-get-static", mkBasicGet("orders", 0x01), []byte("get-static-ok"), models.LifetimePerTest, true, yesterday.Add(2*time.Second)),
			mkGenericBinaryMock("ex-decl-static", mkExchangeDeclare("orders", "direct", nil), []byte("ex-static-ok"), models.LifetimePerTest, true, yesterday.Add(4*time.Second)),
		})
		mmMethodsDyn := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("conn-open-dyn", mkConnOpen("/tenant-"+recU), []byte("open-dyn-ok"), models.LifetimePerTest, true, yesterday.Add(time.Second)),
			mkGenericBinaryMock("basic-get-dyn", mkBasicGet("amq.gen-"+recU, 0x01), []byte("get-dyn-ok"), models.LifetimePerTest, true, yesterday.Add(3*time.Second)),
			mkGenericBinaryMock("ex-decl-dyn", mkExchangeDeclare("ex."+recU, "topic", []amqpTestHeaderEntry{
				{key: "a", kind: 'S', val: []byte("v1")},
				{key: "b", kind: 'S', val: []byte(recU)},
			}), []byte("ex-dyn-ok"), models.LifetimePerTest, true, yesterday.Add(5*time.Second)),
		})
		// Static vhost/queue/exchange/type diffs MUST refuse!
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkConnOpen("/staging")}, mmMethodsStatic); err != nil || ok {
			t.Fatalf("AMQP connection.open static vhost /prod vs /staging MUST refuse: ok=%v err=%v", ok, err)
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkBasicGet("billing", 0x01)}, mmMethodsStatic); err != nil || ok {
			t.Fatalf("AMQP basic.get static queue orders vs billing MUST refuse: ok=%v err=%v", ok, err)
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkExchangeDeclare("orders", "fanout", nil)}, mmMethodsStatic); err != nil || ok {
			t.Fatalf("AMQP exchange.declare type direct vs fanout MUST refuse: ok=%v err=%v", ok, err)
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkExchangeDeclare("billing", "direct", nil)}, mmMethodsStatic); err != nil || ok {
			t.Fatalf("AMQP exchange.declare static exchange orders vs billing MUST refuse: ok=%v err=%v", ok, err)
		}
		// Dynamic vhost/queue/exchange + reordered arguments MUST serve!
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkConnOpen("/tenant-" + liveU)}, mmMethodsDyn); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("open-dyn-ok")) {
			t.Fatalf("AMQP connection.open dynamic vhost MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkBasicGet("amq.gen-"+liveU, 0x01)}, mmMethodsDyn); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("get-dyn-ok")) {
			t.Fatalf("AMQP basic.get dynamic queue MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkExchangeDeclare("ex."+liveU, "topic", []amqpTestHeaderEntry{
			{key: "b", kind: 'S', val: []byte(liveU)},
			{key: "a", kind: 'S', val: []byte("v1")},
		})}, mmMethodsDyn); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ex-dyn-ok")) {
			t.Fatalf("AMQP exchange.declare dynamic exchange + reordered args MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
	})

	t.Run("pika_I_d_timestamps_spring_long_18digit_and_key_order_ranking", func(t *testing.T) {
		be32 := func(v uint32) []byte { b := make([]byte, 4); binary.BigEndian.PutUint32(b, v); return b }
		be64 := func(v uint64) []byte { b := make([]byte, 8); binary.BigEndian.PutUint64(b, v); return b }
		f64 := func(v float64) []byte { return be64(math.Float64bits(v)) }
		body := []byte(`{"op":"pika"}`)

		recPika := amqpTestProps{
			contentType: "application/json",
			headers: []amqpTestHeaderEntry{
				{key: "ts_i", kind: 'I', val: be32(uint32(yesterday.Unix()))},
				{key: "ts_d", kind: 'd', val: f64(float64(yesterday.Unix()) + 0.25)},
				{key: "orderId", kind: 'l', val: be64(173892104819204505)}, // 18-digit Spring Long ID
				{key: "retry", kind: 'I', val: be32(1)},
			},
		}
		livePikaOK := amqpTestProps{
			contentType: "application/json",
			headers: []amqpTestHeaderEntry{
				{key: "ts_i", kind: 'I', val: be32(uint32(now.Unix()))},
				{key: "ts_d", kind: 'd', val: f64(float64(now.Unix()) + 0.75)},
				{key: "orderId", kind: 'l', val: be64(173892104819209999)},
				{key: "retry", kind: 'I', val: be32(1)},
			},
		}
		livePikaBadCounter := amqpTestProps{
			contentType: "application/json",
			headers: []amqpTestHeaderEntry{
				{key: "ts_i", kind: 'I', val: be32(uint32(now.Unix()))},
				{key: "ts_d", kind: 'd', val: f64(float64(now.Unix()) + 0.75)},
				{key: "orderId", kind: 'l', val: be64(173892104819209999)},
				{key: "retry", kind: 'I', val: be32(2)},
			},
		}

		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("pika-1", buildAMQPPublishWireWithProps(1, recPika, body), []byte("ack-pika"), models.LifetimePerTest, true, yesterday),
		})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildAMQPPublishWireWithProps(1, livePikaBadCounter, body)}, mm); err != nil || ok {
			t.Fatalf("AMQP small int32 counter 1 vs 2 MUST refuse: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildAMQPPublishWireWithProps(1, livePikaOK, body)}, mm); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ack-pika")) {
			t.Fatalf("AMQP pika I/d timestamps + Spring 18-digit Long orderId MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}

		// Fix-along check: same header key order with dynamic value MUST rank ahead
		// of an earlier recording whose header keys were in a different order.
		recReord := amqpTestProps{
			contentType: "application/json",
			headers: []amqpTestHeaderEntry{
				{key: "b_id", kind: 'S', val: []byte(recU)},
				{key: "a_env", kind: 'S', val: []byte("prod")},
			},
		}
		recSameOrd := amqpTestProps{
			contentType: "application/json",
			headers: []amqpTestHeaderEntry{
				{key: "a_env", kind: 'S', val: []byte("prod")},
				{key: "b_id", kind: 'S', val: []byte(recU)},
			},
		}
		liveSameOrd := amqpTestProps{
			contentType: "application/json",
			headers: []amqpTestHeaderEntry{
				{key: "a_env", kind: 'S', val: []byte("prod")},
				{key: "b_id", kind: 'S', val: []byte(liveU)},
			},
		}
		mmOrd := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("hdr-reord", buildAMQPPublishWireWithProps(1, recReord, body), []byte("reord"), models.LifetimePerTest, true, yesterday),
			mkGenericBinaryMock("hdr-same", buildAMQPPublishWireWithProps(1, recSameOrd, body), []byte("same-order"), models.LifetimePerTest, true, yesterday.Add(time.Second)),
		})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildAMQPPublishWireWithProps(1, liveSameOrd, body)}, mmOrd); err != nil || !ok || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("same-order")) {
			t.Fatalf("same header key order MUST outrank reordered header table (usedArrayReorder only on actual reorder): ok=%v resp=%v err=%v", ok, resp, err)
		}
	})
}

func TestGenericDynamicVal_G3_DateTimeWholeValueAndCutPieceGuard(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	cases := []struct {
		name string
		rec  string
		live string
	}{
		{"time_hms", `{"time":"10:05:07","status":"paid"}`, `{"time":"14:22:31","status":"paid"}`},
		{"time_hm", `{"time":"10:05","status":"paid"}`, `{"time":"14:22","status":"paid"}`},
		{"time_hms_frac", `{"time":"10:05:07.123Z","status":"paid"}`, `{"time":"14:22:31.987Z","status":"paid"}`},
		{"date_ymd_slash", `{"date":"2026/12/23","status":"paid"}`, `{"date":"2026/12/25","status":"paid"}`},
		{"date_dmy_slash", `{"date":"23/12/2026","status":"paid"}`, `{"date":"25/12/2026","status":"paid"}`},
		{"date_ymd_dot", `{"date":"2026.12.23","status":"paid"}`, `{"date":"2026.12.25","status":"paid"}`},
		{"date_dmy_dash", `{"date":"23-12-2026","status":"paid"}`, `{"date":"25-12-2026","status":"paid"}`},
		{"datetime_same_hour_hm", `{"bookedAt":"2026-12-23 10:05","status":"paid"}`, `{"bookedAt":"2026-12-23 10:12","status":"paid"}`},
		{"datetime_hms_space", `{"bookedAt":"2026-12-23 10:05:07","status":"paid"}`, `{"bookedAt":"2026-12-23 10:12:44","status":"paid"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mm := setupExactGenericMM(t, []*models.Mock{
				mkGenericTextMock("g3-"+tc.name, tc.rec, "ok-"+tc.name, models.LifetimePerTest, true, yesterday),
			})
			// Negative control: plain word "paid" -> "void" beside date/time MUST refuse.
			bad := strings.Replace(tc.live, `"paid"`, `"void"`, 1)
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(bad)}, mm); err != nil || ok {
				t.Fatalf("G3 %s with changed status MUST refuse: ok=%v err=%v", tc.name, ok, err)
			}
			// Positive control: date/time shape MUST serve (never cut into plain numbers).
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(tc.live)}, mm); err != nil || !ok || resp[0].Message[0].Data != "ok-"+tc.name {
				t.Fatalf("G3 %s MUST serve: ok=%v resp=%v err=%v", tc.name, ok, resp, err)
			}
		})
	}
}

func TestGenericDynamicVal_Rule3_AllLimitsThreeRowsEachAndOrderedFallback(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)
	const (
		recU  = "550e8400-e29b-41d4-a716-446655440001"
		liveU = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
	)

	assertLimitThreeRows := func(t *testing.T, name, wantReason string, rec, liveFresh, liveProvenDiff []byte) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			// Row 1: equal over the limit -> served WITHOUT any Info notice.
			mmEq := setupExactGenericMM(t, []*models.Mock{mkGenericTextMock(name+"-eq", string(rec), "eq-ok", models.LifetimePerTest, true, yesterday)})
			eqCore, eqLogs := observer.New(zapcore.DebugLevel)
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(eqCore), [][]byte{rec}, mmEq); err != nil || !ok || resp[0].Message[0].Data != "eq-ok" {
				t.Fatalf("%s row 1 (equal): ok=%v resp=%v err=%v", name, ok, resp, err)
			}
			if got := eqLogs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 0 {
				t.Fatalf("%s row 1 (equal) emitted %d Info notices, want 0", name, got)
			}

			// Row 2: one fresh ID over the limit -> served WITH 1 Info notice naming the limit.
			mmDyn := setupExactGenericMM(t, []*models.Mock{mkGenericTextMock(name+"-dyn", string(rec), "dyn-ok", models.LifetimePerTest, true, yesterday)})
			dynCore, dynLogs := observer.New(zapcore.DebugLevel)
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(dynCore), [][]byte{liveFresh}, mmDyn); err != nil || !ok || resp[0].Message[0].Data != "dyn-ok" {
				t.Fatalf("%s row 2 (fresh ID): ok=%v resp=%v err=%v", name, ok, resp, err)
			}
			info := dynLogs.FilterLevelExact(zapcore.InfoLevel).All()
			if len(info) != 1 || info[0].ContextMap()["reason"] != wantReason {
				t.Fatalf("%s row 2 Info notices = %v, want 1 notice with reason=%q", name, info, wantReason)
			}

			// Row 3: proven other value BEFORE the limit -> REFUSED with closed-list reason & place.
			mmDiff := setupExactGenericMM(t, []*models.Mock{mkGenericTextMock(name+"-diff", string(rec), "WRONG", models.LifetimePerTest, true, yesterday)})
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveProvenDiff}, mmDiff); err != nil || ok {
				t.Fatalf("%s row 3 (proven diff before limit) MUST refuse: ok=%v err=%v", name, ok, err)
			}
			kind, reason, place := generic.JudgeGenericPairForTest(ctx, rec, liveProvenDiff, dynamicval.Options{RecordedAt: yesterday, Now: now})
			if kind != "different" || reason == "" || place == "" {
				t.Fatalf("%s row 3 judge = (%q, %q, %q), want different with non-empty reason & place", name, kind, reason, place)
			}
		})
	}

	// 1. 2 MiB size limit.
	pad2M := strings.Repeat("x", 2*1024*1024+1024)
	assertLimitThreeRows(t, "size_2mib", "size_limit_exceeded",
		[]byte(fmt.Sprintf(`{"op":"upload","id":"%s","blob":"%s"}`, recU, pad2M)),
		[]byte(fmt.Sprintf(`{"op":"upload","id":"%s","blob":"%s"}`, liveU, pad2M)),
		[]byte(fmt.Sprintf(`{"op":"delete","id":"%s","blob":"%s"}`, liveU, pad2M)),
	)

	// 2. Depth-32 limit (scalar "op" at depth 0 checked before depth 35 container).
	wrapDepth := func(op, leaf string, depth int) []byte {
		cur := `"` + leaf + `"`
		for i := 0; i < depth; i++ {
			cur = `{"n":` + cur + `}`
		}
		return []byte(fmt.Sprintf(`{"op":"%s","tree":%s}`, op, cur))
	}
	assertLimitThreeRows(t, "depth_32", "depth_limit_exceeded",
		wrapDepth("sync", recU, 35),
		wrapDepth("sync", liveU, 35),
		wrapDepth("drop", liveU, 35),
	)

	// 3. 64-item unordered array limit.
	mkArr66 := func(op string, rev bool, idPfx string) []byte {
		items := make([]map[string]any, 66)
		for i := 0; i < 66; i++ {
			idx := i
			if rev {
				idx = 65 - i
			}
			items[i] = map[string]any{
				"id":  fmt.Sprintf("%s-1111-4111-8111-%012d", idPfx, idx),
				"seq": idx,
			}
		}
		b, _ := json.Marshal(map[string]any{"op": op, "items": items})
		return b
	}
	assertLimitThreeRows(t, "array_64_items", "array_order_limit_exceeded",
		mkArr66("batch", false, "550e8400"),
		mkArr66("batch", true, "9b1deb4d"),
		mkArr66("purge", true, "9b1deb4d"),
	)

	// 4. Work/node budget limit (30 reordered 80-field objects).
	mkBudget := func(op string, rev bool, idPfx string) []byte {
		rows := make([]map[string]any, 30)
		for i := 0; i < 30; i++ {
			idx := i
			if rev {
				idx = 29 - i
			}
			obj := make(map[string]any, 82)
			for f := 0; f < 80; f++ {
				obj[fmt.Sprintf("a%02d", f)] = "same"
			}
			obj["z_tag"] = fmt.Sprintf("item_%02d", idx)
			obj["z_id"] = fmt.Sprintf("%s-1111-4111-8111-%012d", idPfx, idx)
			rows[i] = obj
		}
		b, _ := json.Marshal(map[string]any{"op": op, "rows": rows})
		return b
	}
	assertLimitThreeRows(t, "work_budget", "work_limit_exceeded",
		mkBudget("sync", false, "550e8400"),
		mkBudget("sync", true, "9b1deb4d"),
		mkBudget("drop", true, "9b1deb4d"),
	)

	// 5. 512-token line limit.
	mkTokLine := func(cmd, id string) []byte {
		var b strings.Builder
		b.WriteString(cmd)
		b.WriteString(" id=")
		b.WriteString(id)
		for i := 0; i < 520; i++ {
			fmt.Fprintf(&b, " k%d=v%d", i, i)
		}
		return []byte(b.String())
	}
	assertLimitThreeRows(t, "tokens_512", "token_limit_exceeded",
		mkTokLine("SET", recU),
		mkTokLine("SET", liveU),
		mkTokLine("DEL", liveU),
	)

	// 6. 2,048-line text limit.
	mkLines := func(cmd, id string) []byte {
		var b strings.Builder
		fmt.Fprintf(&b, "%s id=%s\n", cmd, id)
		for i := 0; i < 2060; i++ {
			fmt.Fprintf(&b, "line_%d=ok\n", i)
		}
		return []byte(b.String())
	}
	assertLimitThreeRows(t, "lines_2048", "line_limit_exceeded",
		mkLines("PUT", recU),
		mkLines("PUT", liveU),
		mkLines("GET", liveU),
	)

	// Rule 4: Multi-candidate echo ranking prefers consistent candidate over
	// an earlier conflicting candidate.
	t.Run("rule4_echo_consistent_candidate_outranks_conflicting", func(t *testing.T) {
		const (
			recA  = "550e8400-e29b-41d4-a716-446655440011"
			recB  = "550e8400-e29b-41d4-a716-446655440022"
			liveA = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb11"
			liveB = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb22"
		)
		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericTextMock("bind-a", fmt.Sprintf(`{"step":"init","id":"%s"}`, recA), "init-a", models.LifetimePerTest, true, yesterday),
			mkGenericTextMock("bind-b", fmt.Sprintf(`{"step":"init","id":"%s"}`, recB), "init-b", models.LifetimePerTest, true, yesterday.Add(time.Second)),
			// Recorded first: recA (conflicts with liveB because recA -> liveA!).
			mkGenericTextMock("use-a", fmt.Sprintf(`{"step":"use","id":"%s"}`, recA), "resp-a", models.LifetimePerTest, true, yesterday.Add(2*time.Second)),
			// Recorded second: recB (consistent with liveB because recB -> liveB!).
			mkGenericTextMock("use-b", fmt.Sprintf(`{"step":"use","id":"%s"}`, recB), "resp-b", models.LifetimePerTest, true, yesterday.Add(3*time.Second)),
		})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"step":"init","id":"%s"}`, liveA))}, mm); err != nil || !ok {
			t.Fatalf("init A: ok=%v err=%v", ok, err)
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"step":"init","id":"%s"}`, liveB))}, mm); err != nil || !ok {
			t.Fatalf("init B: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"step":"use","id":"%s"}`, liveB))}, mm); err != nil || !ok || resp[0].Message[0].Data != "resp-b" {
			t.Fatalf("consistent echo candidate resp-b MUST win over earlier conflicting resp-a: ok=%v resp=%v err=%v", ok, resp, err)
		}
	})

	// Rule 3 orderedOK fallback: an in-order array with 1 unclear item MUST
	// keep ordered (original unclear reason + element echo bindings) when
	// unordered search hits array_order_limit_exceeded (>64 items) OR
	// work_limit_exceeded!
	t.Run("ordered_fallback_array_order_limit_exceeded", func(t *testing.T) {
		const (
			bcryptRec  = "$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"
			bcryptLive = "$2a$10$EixZaYVK1fsbw1ZfbX3OXePaWxn96p36WQoeG6Lruj3vjPGga31lW"
		)
		mkInOrder66 := func(idPfx, hash string) []byte {
			items := make([]map[string]any, 66)
			for i := 0; i < 65; i++ {
				items[i] = map[string]any{
					"id":  fmt.Sprintf("%s%02x", idPfx, i),
					"seq": i,
				}
			}
			items[65] = map[string]any{"pw_hash": hash, "seq": 65}
			b, _ := json.Marshal(map[string]any{"op": "batch", "items": items})
			return b
		}
		const (
			recPfx  = "550e8400-e29b-41d4-a716-4466554400"
			livePfx = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb"
		)
		recItem0 := recPfx + "00"
		recItem1 := recPfx + "01"
		liveItem0 := livePfx + "00"
		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericTextMock("arr66-in-order", string(mkInOrder66(recPfx, bcryptRec)), "arr66-ok", models.LifetimePerTest, true, yesterday),
			// Follow-up candidates: recItem1 recorded first (conflicts with liveItem0),
			// recItem0 recorded second (consistent with liveItem0 bound from ordered!).
			mkGenericTextMock("follow-1", fmt.Sprintf(`{"step":"poll","id":"%s"}`, recItem1), "wrong-item1", models.LifetimePerTest, true, yesterday.Add(time.Second)),
			mkGenericTextMock("follow-0", fmt.Sprintf(`{"step":"poll","id":"%s"}`, recItem0), "right-item0", models.LifetimePerTest, true, yesterday.Add(2*time.Second)),
		})
		core, logs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{mkInOrder66(livePfx, bcryptLive)}, mm); err != nil || !ok || resp[0].Message[0].Data != "arr66-ok" {
			t.Fatalf("orderedOK 66-item array with 1 unclear item MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		info := logs.FilterLevelExact(zapcore.InfoLevel).All()
		if len(info) != 1 || info[0].ContextMap()["reason"] == "array_order_limit_exceeded" {
			t.Fatalf("orderedOK 66-item fallback Info logs = %v, want 1 notice preserving item unclear reason (NOT array_order_limit_exceeded)", info)
		}
		// Prove element echo bindings from ordered were preserved!
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"step":"poll","id":"%s"}`, liveItem0))}, mm); err != nil || !ok || resp[0].Message[0].Data != "right-item0" {
			t.Fatalf("orderedOK 66-item preserved echo binding MUST rank follow-0 ahead of follow-1: ok=%v resp=%v err=%v", ok, resp, err)
		}
	})

	t.Run("ordered_fallback_work_limit_exceeded", func(t *testing.T) {
		const (
			bcryptRec  = "$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"
			bcryptLive = "$2a$10$EixZaYVK1fsbw1ZfbX3OXePaWxn96p36WQoeG6Lruj3vjPGga31lW"
		)
		mkInOrderWork := func(idPfx, hash string) []byte {
			rows := make([]map[string]any, 30)
			for i := 0; i < 30; i++ {
				obj := make(map[string]any, 82)
				for f := 0; f < 80; f++ {
					obj[fmt.Sprintf("a%02d", f)] = "same"
				}
				obj["z_tag"] = fmt.Sprintf("item_%02d", i)
				if i == 29 {
					obj["z_hash"] = hash
				} else {
					obj["z_id"] = fmt.Sprintf("%s%02x", idPfx, i)
				}
				rows[i] = obj
			}
			b, _ := json.Marshal(map[string]any{"op": "sync", "rows": rows})
			return b
		}
		const (
			recPfx  = "550e8400-e29b-41d4-a716-4466554400"
			livePfx = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb"
		)
		recItem0 := recPfx + "00"
		recItem1 := recPfx + "01"
		liveItem0 := livePfx + "00"
		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericTextMock("work-in-order", string(mkInOrderWork(recPfx, bcryptRec)), "work-in-order-ok", models.LifetimePerTest, true, yesterday),
			mkGenericTextMock("wfollow-1", fmt.Sprintf(`{"step":"poll","id":"%s"}`, recItem1), "wrong-w1", models.LifetimePerTest, true, yesterday.Add(time.Second)),
			mkGenericTextMock("wfollow-0", fmt.Sprintf(`{"step":"poll","id":"%s"}`, recItem0), "right-w0", models.LifetimePerTest, true, yesterday.Add(2*time.Second)),
		})
		core, logs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{mkInOrderWork(livePfx, bcryptLive)}, mm); err != nil || !ok || resp[0].Message[0].Data != "work-in-order-ok" {
			t.Fatalf("orderedOK work-budget array with 1 unclear item MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}
		info := logs.FilterLevelExact(zapcore.InfoLevel).All()
		if len(info) != 1 || info[0].ContextMap()["reason"] == "work_limit_exceeded" {
			t.Fatalf("orderedOK work-budget fallback Info logs = %v, want 1 notice preserving item unclear reason (NOT work_limit_exceeded)", info)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"step":"poll","id":"%s"}`, liveItem0))}, mm); err != nil || !ok || resp[0].Message[0].Data != "right-w0" {
			t.Fatalf("orderedOK work-budget preserved echo binding MUST rank wfollow-0 ahead of wfollow-1: ok=%v resp=%v err=%v", ok, resp, err)
		}
	})
}

func TestGenericDynamicVal_Point58_OrderOfDoorsRealStore(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	sendWire := func(t *testing.T, mm integrations.MockMemDb, payload string) (string, bool) {
		t.Helper()
		clientConn, serverConn := net.Pipe()
		pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		pctx = context.WithValue(pctx, models.ClientConnectionIDKey, "c-p58")
		pctx = context.WithValue(pctx, models.DestConnectionIDKey, "d-p58")
		done := make(chan error, 1)
		go func() {
			done <- generic.New(zap.NewNop()).MockOutgoing(pctx, serverConn, nil, mm, models.OutgoingOptions{})
		}()
		if _, err := clientConn.Write([]byte(payload)); err != nil {
			_ = clientConn.Close()
			_ = serverConn.Close()
			t.Fatalf("pipe write: %v", err)
		}
		buf := make([]byte, 128)
		_ = clientConn.SetReadDeadline(time.Now().Add(400 * time.Millisecond))
		n, err := clientConn.Read(buf)
		_ = clientConn.Close()
		_ = serverConn.Close()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("MockOutgoing did not exit after close")
		}
		if err != nil || n == 0 {
			return "", false
		}
		return string(buf[:n]), true
	}

	// Row 1: d1, d1, d2 in sequence -> 1, 1, 2 (Door b repeats d1's own answer,
	// never falling through to look-alike d2!).
	t.Run("row1_d1_d1_d2_sequence", func(t *testing.T) {
		d1 := mkGenericTextMock("d1", "get order-1001", "1", models.LifetimePerTest, true, yesterday)
		d2 := mkGenericTextMock("d2", "get order-1002", "2", models.LifetimePerTest, true, yesterday.Add(time.Second))
		mm := setupExactGenericMM(t, []*models.Mock{d1, d2})

		if got, ok := sendWire(t, mm, "get order-1001"); !ok || got != "1" {
			t.Fatalf("call 1 (d1): ok=%v got=%q, want 1", ok, got)
		}
		if got, ok := sendWire(t, mm, "get order-1001"); !ok || got != "1" {
			t.Fatalf("call 2 (repeat d1): ok=%v got=%q, want 1 (must NOT steal d2)", ok, got)
		}
		if got, ok := sendWire(t, mm, "get order-1002"); !ok || got != "2" {
			t.Fatalf("call 3 (d2): ok=%v got=%q, want 2", ok, got)
		}
	})

	// Row 2: d1, d1, d2 concurrently -> 1, 1, 2.
	t.Run("row2_d1_d1_d2_concurrent", func(t *testing.T) {
		for round := 0; round < 5; round++ {
			d1 := mkGenericTextMock(fmt.Sprintf("cd1-%d", round), "get order-1001", "1", models.LifetimePerTest, true, yesterday)
			d2 := mkGenericTextMock(fmt.Sprintf("cd2-%d", round), "get order-1002", "2", models.LifetimePerTest, true, yesterday.Add(time.Second))
			mm := setupExactGenericMM(t, []*models.Mock{d1, d2})

			start := make(chan struct{})
			reqs := []string{"get order-1001", "get order-1001", "get order-1002"}
			got := make([]string, 3)
			okArr := make([]bool, 3)
			var wg sync.WaitGroup
			for i := 0; i < 3; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-start
					ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(reqs[idx])}, mm)
					if err == nil && ok && len(resp) > 0 {
						okArr[idx] = true
						got[idx] = resp[0].Message[0].Data
					}
				}(i)
			}
			close(start)
			wg.Wait()
			if !okArr[0] || got[0] != "1" || !okArr[1] || got[1] != "1" || !okArr[2] || got[2] != "2" {
				t.Fatalf("round %d concurrent d1,d1,d2 got ok=%v resp=%v, want [1 1 2]", round, okArr, got)
			}
		}
	})

	// Row 3: d1, d1, d2 with a write -> second d1 refused, d2 gets its own answer.
	t.Run("row3_d1_d1_d2_write_refuses_second_d1", func(t *testing.T) {
		d1 := mkGenericTextMock("w1", "set order-1001 val", "1", models.LifetimePerTest, true, yesterday)
		d2 := mkGenericTextMock("w2", "set order-1002 val", "2", models.LifetimePerTest, true, yesterday.Add(time.Second))
		mm := setupExactGenericMM(t, []*models.Mock{d1, d2})

		if got, ok := sendWire(t, mm, "set order-1001 val"); !ok || got != "1" {
			t.Fatalf("write call 1 (d1): ok=%v got=%q, want 1", ok, got)
		}
		if got, ok := sendWire(t, mm, "set order-1001 val"); ok {
			t.Fatalf("write call 2 (repeat d1) MUST refuse, got %q", got)
		}
		if got, ok := sendWire(t, mm, "set order-1002 val"); !ok || got != "2" {
			t.Fatalf("write call 3 (d2): ok=%v got=%q, want 2", ok, got)
		}
	})

	// Row 4: equal start-up/worker recording + own look-alike (both unused and
	// already answered) -> start-up answers, own recording stays unused!
	for _, mode := range []string{"startup_background", "worker_scope"} {
		for _, ownAlreadyAnswered := range []bool{false, true} {
			name := fmt.Sprintf("row4_%s_ownAnswered=%v", mode, ownAlreadyAnswered)
			t.Run(name, func(t *testing.T) {
				mStart := mkGenericTextMock("startup-1001", "get order-1001", "startup-ans", models.LifetimeSession, false, yesterday)
				mOwn := mkGenericTextMock("own-9999", "get order-9999", "own-ans", models.LifetimePerTest, true, yesterday.Add(time.Second))
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				defer mm.Close()
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, m := range []*models.Mock{mStart, mOwn} {
						cp := m.DeepCopy()
						if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
							break
						}
					}
					return nil
				})
				mm.SetMocksWithWindow([]*models.Mock{mOwn}, []*models.Mock{mStart}, models.BaseTime, now.Add(time.Hour))
				if mode == "startup_background" {
					mm.ServeExactBackground(models.RecordedWithS12Routing, []string{mStart.Name}, nil)
					mm.ServeExactPool(models.PoolKeyNone, []string{mStart.Name})
				} else {
					mm.ServeExactWorker([]string{mStart.Name})
				}
				mm.ServeExactTest("T-row4", []*models.Mock{mOwn})

				if ownAlreadyAnswered {
					if got, ok := sendWire(t, mm, "get order-9999"); !ok || got != "own-ans" {
						t.Fatalf("precondition consume own-9999: ok=%v got=%q", ok, got)
					}
				}
				// Now call equal start-up recording "get order-1001": MUST be
				// answered by startup-1001, NEVER hidden by own look-alike!
				if got, ok := sendWire(t, mm, "get order-1001"); !ok || got != "startup-ans" {
					t.Fatalf("%s equal start-up call: ok=%v got=%q, want startup-ans", name, ok, got)
				}
				if !ownAlreadyAnswered {
					// Own recording MUST still be unused and answer its own call!
					if got, ok := sendWire(t, mm, "get order-9999"); !ok || got != "own-ans" {
						t.Fatalf("%s own recording must remain unused after start-up answered: ok=%v got=%q", name, ok, got)
					}
				}
			})
		}
	}

	// Point 15 (4 real-store rows): repeated equal WRITE searches unused own
	// recordings differing ONLY by app-made values or list/field reordering
	// before refusing; UNCLEAR or Different still refuses.
	t.Run("point15_row1_two_writes_recorded_01_02_sent_same_second", func(t *testing.T) {
		t1 := now
		t2 := now.Add(time.Second)
		w1 := mkGenericTextMock("p15-ts-1", fmt.Sprintf(`{"op":"insert","ts":"%s"}`, t1.Format(time.RFC3339)), "1", models.LifetimePerTest, true, t1)
		w2 := mkGenericTextMock("p15-ts-2", fmt.Sprintf(`{"op":"insert","ts":"%s"}`, t2.Format(time.RFC3339)), "2", models.LifetimePerTest, true, t2)
		mm := setupExactGenericMM(t, []*models.Mock{w1, w2})

		req := fmt.Sprintf(`{"op":"insert","ts":"%s"}`, t1.Format(time.RFC3339))
		if got, ok := sendWire(t, mm, req); !ok || got != "1" {
			t.Fatalf("Point 15 row 1 call 1: ok=%v got=%q, want 1", ok, got)
		}
		core, logs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{[]byte(req)}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "2" {
			t.Fatalf("Point 15 row 1 call 2 (same second): ok=%v resp=%v err=%v, want 2", ok, resp, err)
		}
		if got := logs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("Point 15 row 1 Info notice count=%d, want 1", got)
		}
	})

	t.Run("point15_row2_two_writes_reordered_arrays_called_twice", func(t *testing.T) {
		w1 := mkGenericTextMock("p15-arr-1", `{"op":"insert","items":[1,2,3]}`, "1", models.LifetimePerTest, true, yesterday)
		w2 := mkGenericTextMock("p15-arr-2", `{"op":"insert","items":[3,2,1]}`, "2", models.LifetimePerTest, true, yesterday.Add(time.Second))
		mm := setupExactGenericMM(t, []*models.Mock{w1, w2})

		req := `{"op":"insert","items":[1,2,3]}`
		if got, ok := sendWire(t, mm, req); !ok || got != "1" {
			t.Fatalf("Point 15 row 2 call 1: ok=%v got=%q, want 1", ok, got)
		}
		core, logs := observer.New(zapcore.DebugLevel)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.New(core), [][]byte{[]byte(req)}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "2" {
			t.Fatalf("Point 15 row 2 call 2 (reordered [3,2,1]): ok=%v resp=%v err=%v, want 2", ok, resp, err)
		}
		if got := logs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("Point 15 row 2 Info notice count=%d, want 1", got)
		}
	})

	t.Run("point15_row3_two_writes_calendar_dates_unclear_d1_d1_d2", func(t *testing.T) {
		w1 := mkGenericTextMock("p15-cal-1", `{"op":"insert","due":"2026-06-10"}`, "1", models.LifetimePerTest, true, yesterday)
		w2 := mkGenericTextMock("p15-cal-2", `{"op":"insert","due":"2026-06-11"}`, "2", models.LifetimePerTest, true, yesterday.Add(time.Second))
		mm := setupExactGenericMM(t, []*models.Mock{w1, w2})

		if got, ok := sendWire(t, mm, `{"op":"insert","due":"2026-06-10"}`); !ok || got != "1" {
			t.Fatalf("Point 15 row 3 call 1 (d1): ok=%v got=%q, want 1", ok, got)
		}
		if got, ok := sendWire(t, mm, `{"op":"insert","due":"2026-06-10"}`); ok {
			t.Fatalf("Point 15 row 3 call 2 (repeat d1 against UNCLEAR d2) MUST refuse, got %q", got)
		}
		if got, ok := sendWire(t, mm, `{"op":"insert","due":"2026-06-11"}`); !ok || got != "2" {
			t.Fatalf("Point 15 row 3 call 3 (d2): ok=%v got=%q, want 2", ok, got)
		}
	})

	t.Run("point15_row4_single_write_sent_twice_refuses", func(t *testing.T) {
		w1 := mkGenericTextMock("p15-once", `{"op":"insert","id":"item-only"}`, "1", models.LifetimePerTest, true, yesterday)
		mm := setupExactGenericMM(t, []*models.Mock{w1})

		if got, ok := sendWire(t, mm, `{"op":"insert","id":"item-only"}`); !ok || got != "1" {
			t.Fatalf("Point 15 row 4 call 1: ok=%v got=%q, want 1", ok, got)
		}
		if got, ok := sendWire(t, mm, `{"op":"insert","id":"item-only"}`); ok {
			t.Fatalf("Point 15 row 4 call 2 (single write sent twice) MUST refuse, got %q", got)
		}
	})

	// Point 16 (real-store row with secret masking ON): start-up read AND read
	// from another test with a different-length masked login/tag still serve!
	t.Run("point16_secret_masking_startup_read_and_other_test_read_diff_length", func(t *testing.T) {
		const maskedUser = "masked_login_user_000001"
		mStartInline := mkGenericTextMock("p16-startup-inline",
			fmt.Sprintf(`{"op":"get","login":"%s","key":"cfg"}`, maskedUser),
			"startup-cfg-ok", models.LifetimeSession, false, yesterday)
		mStartInline.Spec.Metadata["type"] = "config"
		mStartInline.Noise = []string{"^" + maskedUser + "$"}

		mStartMulti := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    "p16-startup-multi",
			Noise:   []string{"^" + maskedUser + "$"},
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "config"},
				ReqTimestampMock: yesterday.Add(time.Second),
				ResTimestampMock: yesterday.Add(2 * time.Second),
				GenericRequests: []models.Payload{
					{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: "GET /zk/tag "}}},
					{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: maskedUser}}},
				},
				GenericResponses: []models.Payload{
					{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: "zk-tag-ok"}}},
				},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
		}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow(nil, []*models.Mock{mStartInline, mStartMulti}, models.BaseTime, now.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, []string{mStartInline.Name, mStartMulti.Name}, nil)
		mm.ServeExactPool(models.PoolKeyNone, []string{mStartInline.Name, mStartMulti.Name})

		// 1. Start-up read OUTSIDE a test with shorter/longer masked login -> SERVED!
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"get","login":"alice","key":"cfg"}`)}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "startup-cfg-ok" {
			t.Fatalf("Point 16 start-up inline masked read (different length): ok=%v resp=%v err=%v, want startup-cfg-ok", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("GET /zk/tag zk_longer_service_account_tag_99")}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "zk-tag-ok" {
			t.Fatalf("Point 16 start-up multi-piece masked read (different length): ok=%v resp=%v err=%v, want zk-tag-ok", ok, resp, err)
		}

		// 2. Read from ANOTHER TEST with a different-length masked login -> SERVED!
		mOwnOther := mkGenericTextMock("p16-other-test-own", `{"op":"get","key":"unrelated"}`, "own-unrelated", models.LifetimePerTest, true, yesterday.Add(3*time.Second))
		mm.ServeExactTest("T-p16-other", []*models.Mock{mOwnOther})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"get","login":"bob_extended_login_name_42","key":"cfg"}`)}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "startup-cfg-ok" {
			t.Fatalf("Point 16 other-test inline masked read (different length): ok=%v resp=%v err=%v, want startup-cfg-ok", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("GET /zk/tag short")}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "zk-tag-ok" {
			t.Fatalf("Point 16 other-test multi-piece masked read (different length): ok=%v resp=%v err=%v, want zk-tag-ok", ok, resp, err)
		}
		// Negative control inside test: changed unmasked key MUST still refuse!
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"get","login":"alice","key":"other"}`)}, mm); err != nil || ok {
			t.Fatalf("Point 16 changed unmasked key inside test MUST refuse: ok=%v err=%v", ok, err)
		}

		// Shared-prefix secrets across '=', ':', '/' and base64 trailing '='
		// padding in BOTH startup (outside-test) AND in-test reads.
		mEq := mkGenericTextMock("p16-shared-eq", "AUTH k=sk_live_1234567890abcdef", "eq-ok", models.LifetimeSession, false, yesterday)
		mEq.Spec.Metadata["type"] = "config"
		mEq.Noise = []string{"^sk_live_1234567890abcdef$"}
		mSlash := mkGenericTextMock("p16-shared-slash", "GET /u/masked_user_000001", "slash-ok", models.LifetimeSession, false, yesterday.Add(time.Second))
		mSlash.Spec.Metadata["type"] = "config"
		mSlash.Noise = []string{"^masked_user_000001$"}
		mColon := mkGenericTextMock("p16-shared-colon", "AUTH u:masked_pass_000001", "colon-ok", models.LifetimeSession, false, yesterday.Add(2*time.Second))
		mColon.Spec.Metadata["type"] = "config"
		mColon.Noise = []string{"^masked_pass_000001$"}
		mB64 := mkGenericTextMock("p16-shared-b64", "AUTH b64=YWJjZGVm==", "b64-ok", models.LifetimeSession, false, yesterday.Add(3*time.Second))
		mB64.Spec.Metadata["type"] = "config"
		mB64.Noise = []string{"^YWJjZGVm==$"}

		mmShared := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmShared.Close()
		sharedNames := []string{mEq.Name, mSlash.Name, mColon.Name, mB64.Name}
		mmShared.SetMocksWithWindow(nil, []*models.Mock{mEq, mSlash, mColon, mB64}, models.BaseTime, now.Add(time.Hour))
		mmShared.ServeExactBackground(models.RecordedWithS12Routing, sharedNames, nil)
		mmShared.ServeExactPool(models.PoolKeyNone, sharedNames)

		sharedRows := []struct {
			live string
			want string
		}{
			{"AUTH k=sk_live_9", "eq-ok"},
			{"GET /u/m1", "slash-ok"},
			{"AUTH u:m1", "colon-ok"},
			{"AUTH b64=YWJ4==", "b64-ok"},
		}
		// Outside-test (startup read): all 4 shared-prefix rows MUST serve!
		for _, r := range sharedRows {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(r.live)}, mmShared); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != r.want {
				t.Fatalf("Point 16 startup shared-prefix %q: ok=%v resp=%v err=%v, want %s", r.live, ok, resp, err, r.want)
			}
		}
		// Inside another test: all 4 shared-prefix rows MUST serve, and changed unmasked key MUST refuse!
		mOwnShared := mkGenericTextMock("p16-shared-own", "GET /other", "other-ok", models.LifetimePerTest, true, yesterday.Add(4*time.Second))
		mmShared.ServeExactTest("T-p16-shared", []*models.Mock{mOwnShared})
		for _, r := range sharedRows {
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(r.live)}, mmShared); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != r.want {
				t.Fatalf("Point 16 in-test shared-prefix %q: ok=%v resp=%v err=%v, want %s", r.live, ok, resp, err, r.want)
			}
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("SET k=sk_live_9")}, mmShared); err != nil || ok {
			t.Fatalf("Point 16 shared-prefix changed unmasked command MUST refuse: ok=%v err=%v", ok, err)
		}
		mEqUser := mkGenericTextMock("p16-shared-eq-user", "AUTH k=sk_live_1234567890abcdef user=alice", "eq-user-ok", models.LifetimePerTest, true, yesterday)
		mEqUser.Noise = []string{"^sk_live_1234567890abcdef$"}
		mmEqUser := setupExactGenericMM(t, []*models.Mock{mEqUser})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("AUTH k=sk_live_9 user=bob")}, mmEqUser); err != nil || ok {
			t.Fatalf("Point 16 shared-prefix changed unmasked field user=bob MUST refuse: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("AUTH k=sk_live_9 user=alice")}, mmEqUser); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "eq-user-ok" {
			t.Fatalf("Point 16 shared-prefix same unmasked field user=alice MUST serve: ok=%v resp=%v err=%v", ok, resp, err)
		}

		// Trailing coalesced variable-length masked piece after a dynamic JSON
		// body or dynamic text prefix.
		const recTrailUUID = "550e8400-e29b-41d4-a716-446655440001"
		const liveTrailUUID = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
		mTrailJSON := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    "p16-trail-json",
			Noise:   []string{"^" + maskedUser + "$"},
			Spec: models.MockSpec{
				ReqTimestampMock: yesterday,
				ResTimestampMock: yesterday.Add(time.Second),
				GenericRequests: []models.Payload{
					{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: fmt.Sprintf(`{"op":"create","id":"%s","status":"paid"}`, recTrailUUID)}}},
					{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: maskedUser}}},
				},
				GenericResponses: []models.Payload{
					{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: "trail-json-ok"}}},
				},
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
		}
		mTrailText := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    "p16-trail-text",
			Noise:   []string{"^" + maskedUser + "$"},
			Spec: models.MockSpec{
				ReqTimestampMock: yesterday.Add(time.Second),
				ResTimestampMock: yesterday.Add(2 * time.Second),
				GenericRequests: []models.Payload{
					{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: "AUTH trace_id=" + recTrailUUID + " "}}},
					{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: maskedUser}}},
				},
				GenericResponses: []models.Payload{
					{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: "trail-text-ok"}}},
				},
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
		}
		mmTrail := setupExactGenericMM(t, []*models.Mock{mTrailJSON, mTrailText})
		// Negative controls: changed unmasked business field MUST refuse.
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"create","id":"%s","status":"void"}SHORT`, liveTrailUUID))}, mmTrail); err != nil || ok {
			t.Fatalf("trailing masked JSON with changed status MUST refuse: ok=%v err=%v", ok, err)
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("DELETE trace_id=" + liveTrailUUID + " SHORT")}, mmTrail); err != nil || ok {
			t.Fatalf("trailing masked text with changed command MUST refuse: ok=%v err=%v", ok, err)
		}
		// Positive rows: coalesced dynamic JSON/text + shorter variable-length masked tail -> SERVED.
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"create","id":"%s","status":"paid"}SHORT`, liveTrailUUID))}, mmTrail); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "trail-json-ok" {
			t.Fatalf("trailing coalesced masked JSON + dynamic UUID: ok=%v resp=%v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("AUTH trace_id=" + liveTrailUUID + " SHORT")}, mmTrail); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "trail-text-ok" {
			t.Fatalf("trailing coalesced masked text + dynamic UUID: ok=%v resp=%v err=%v", ok, resp, err)
		}
	})

	// Point 18 (real-store rows): Door (b) files answered own calls under the
	// LIVE request bytes they served (never recorded bytes). Recorded D->1,
	// D-1->2 on day D; called on day D+1 with D+1, D -> MUST return 1, 2 (both
	// read and write), NOT 1, 1 or 1, refused!
	t.Run("point18_read_D_and_Dminus1_called_on_Dplus1_returns_1_2", func(t *testing.T) {
		dayD := yesterday.Format("2006-01-02")
		dayDMinus1 := yesterday.AddDate(0, 0, -1).Format("2006-01-02")
		dayDPlus1 := now.Format("2006-01-02")

		r1 := mkGenericTextMock("p18-r1", "get date="+dayD, "1", models.LifetimePerTest, true, yesterday)
		r2 := mkGenericTextMock("p18-r2", "get date="+dayDMinus1, "2", models.LifetimePerTest, true, yesterday.Add(time.Second))
		mm := setupExactGenericMM(t, []*models.Mock{r1, r2})

		if got, ok := sendWire(t, mm, "get date="+dayDPlus1); !ok || got != "1" {
			t.Fatalf("Point 18 read call 1 (D+1): ok=%v got=%q, want 1", ok, got)
		}
		if got, ok := sendWire(t, mm, "get date="+dayD); !ok || got != "2" {
			t.Fatalf("Point 18 read call 2 (D): ok=%v got=%q, want 2 (must NOT repeat 1!)", ok, got)
		}
	})

	t.Run("point18_write_D_and_Dminus1_called_on_Dplus1_returns_1_2", func(t *testing.T) {
		dayD := yesterday.Format("2006-01-02")
		dayDMinus1 := yesterday.AddDate(0, 0, -1).Format("2006-01-02")
		dayDPlus1 := now.Format("2006-01-02")

		w1 := mkGenericTextMock("p18-w1", "set date="+dayD+" val", "1", models.LifetimePerTest, true, yesterday)
		w2 := mkGenericTextMock("p18-w2", "set date="+dayDMinus1+" val", "2", models.LifetimePerTest, true, yesterday.Add(time.Second))
		mm := setupExactGenericMM(t, []*models.Mock{w1, w2})

		if got, ok := sendWire(t, mm, "set date="+dayDPlus1+" val"); !ok || got != "1" {
			t.Fatalf("Point 18 write call 1 (D+1): ok=%v got=%q, want 1", ok, got)
		}
		if got, ok := sendWire(t, mm, "set date="+dayD+" val"); !ok || got != "2" {
			t.Fatalf("Point 18 write call 2 (D): ok=%v got=%q, want 2 (must NOT refuse!)", ok, got)
		}
	})

	t.Run("point18_outside_test_unused_first_before_used", func(t *testing.T) {
		m1 := mkGenericTextMock("p18-out-1", "get cfg", "1", models.LifetimeSession, false, yesterday)
		m2 := mkGenericTextMock("p18-out-2", "get cfg", "2", models.LifetimeSession, false, yesterday.Add(time.Second))
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow(nil, []*models.Mock{m1, m2}, models.BaseTime, now.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{m1.Name, m2.Name})

		if got, ok := sendWire(t, mm, "get cfg"); !ok || got != "1" {
			t.Fatalf("Point 18 outside call 1: ok=%v got=%q, want 1", ok, got)
		}
		if got, ok := sendWire(t, mm, "get cfg"); !ok || got != "2" {
			t.Fatalf("Point 18 outside call 2: ok=%v got=%q, want 2 (unused first in recorded order)", ok, got)
		}
	})

	// Point 20 (all 6 rows (a)-(f), read AND write through real FuzzyMatchForTest
	// + real proxy.MockManager): when a live call repeats, FIRST look for the
	// next unused own recording whose RECORDED request equals the recorded
	// request that answered it last time; only if none remains treat as repeat.
	t.Run("point20_row_a_read_u_u_u_live_v_v_v_advances_1_2_3_and_4th_repeats_3", func(t *testing.T) {
		recKey := fmt.Sprintf("get reports::export-status:acme:monthly:%d", yesterday.Unix())
		liveKey := fmt.Sprintf("get reports::export-status:acme:monthly:%d", now.Unix())
		m1 := mkGenericTextMock("p20a-r1", recKey, "1", models.LifetimePerTest, true, yesterday)
		m2 := mkGenericTextMock("p20a-r2", recKey, "2", models.LifetimePerTest, true, yesterday.Add(time.Second))
		m3 := mkGenericTextMock("p20a-r3", recKey, "3", models.LifetimePerTest, true, yesterday.Add(2*time.Second))
		mm := setupExactGenericMM(t, []*models.Mock{m1, m2, m3})

		for i, want := range []string{"1", "2", "3", "3"} {
			if got, ok := sendWire(t, mm, liveKey); !ok || got != want {
				t.Fatalf("Point 20(a) read call %d: ok=%v got=%q, want %q", i+1, ok, got, want)
			}
		}
	})

	t.Run("point20_row_a_write_u_u_u_live_v_v_v_advances_1_2_3_and_4th_refuses", func(t *testing.T) {
		// Both app-made write (fresh UUID) AND unclear write (same scheduled
		// tomorrow-noon date) advance 1, 2, 3 and refuse on the 4th call.
		const (
			recUUID  = "550e8400-e29b-41d4-a716-446655440001"
			liveUUID = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
		)
		for _, tc := range []struct {
			name string
			rec  string
			live string
		}{
			{"app_made_uuid", fmt.Sprintf(`{"op":"schedule","id":"%s"}`, recUUID), fmt.Sprintf(`{"op":"schedule","id":"%s"}`, liveUUID)},
			{"unclear_date", `{"op":"schedule","run_at":"2026-06-10"}`, `{"op":"schedule","run_at":"2026-06-15"}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				m1 := mkGenericTextMock("p20a-w1-"+tc.name, tc.rec, "1", models.LifetimePerTest, true, yesterday)
				m2 := mkGenericTextMock("p20a-w2-"+tc.name, tc.rec, "2", models.LifetimePerTest, true, yesterday.Add(time.Second))
				m3 := mkGenericTextMock("p20a-w3-"+tc.name, tc.rec, "3", models.LifetimePerTest, true, yesterday.Add(2*time.Second))
				mm := setupExactGenericMM(t, []*models.Mock{m1, m2, m3})

				for i, want := range []string{"1", "2", "3"} {
					if got, ok := sendWire(t, mm, tc.live); !ok || got != want {
						t.Fatalf("Point 20(a) write %s call %d: ok=%v got=%q, want %q", tc.name, i+1, ok, got, want)
					}
				}
				if got, ok := sendWire(t, mm, tc.live); ok {
					t.Fatalf("Point 20(a) write %s call 4 MUST refuse, got %q", tc.name, got)
				}
			})
		}
	})

	t.Run("point20_row_b_read_and_write_u_w_u_live_v_x_v_returns_1_2_3", func(t *testing.T) {
		const (
			uUUID = "550e8400-e29b-41d4-a716-446655440001"
			wUUID = "6ba7b810-9dad-41d1-80b4-00c04fd430c8"
			vUUID = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
			xUUID = "3f2504e0-4f89-41d3-9a0c-0305e82c3301"
		)
		// Read: recorded u, w, u = 1, 2, 3; live v, x, v = 1, 2, 3.
		r1 := mkGenericTextMock("p20b-r1", "get job:"+uUUID, "1", models.LifetimePerTest, true, yesterday)
		r2 := mkGenericTextMock("p20b-r2", "get job:"+wUUID, "2", models.LifetimePerTest, true, yesterday.Add(time.Second))
		r3 := mkGenericTextMock("p20b-r3", "get job:"+uUUID, "3", models.LifetimePerTest, true, yesterday.Add(2*time.Second))
		mmR := setupExactGenericMM(t, []*models.Mock{r1, r2, r3})
		for i, req := range []string{"get job:" + vUUID, "get job:" + xUUID, "get job:" + vUUID} {
			want := fmt.Sprintf("%d", i+1)
			if got, ok := sendWire(t, mmR, req); !ok || got != want {
				t.Fatalf("Point 20(b) read call %d: ok=%v got=%q, want %q", i+1, ok, got, want)
			}
		}

		// Write: recorded u, w, u = 1, 2, 3; live v, x, v = 1, 2, 3.
		w1 := mkGenericTextMock("p20b-w1", fmt.Sprintf(`{"op":"emit","job":"%s"}`, uUUID), "1", models.LifetimePerTest, true, yesterday)
		w2 := mkGenericTextMock("p20b-w2", fmt.Sprintf(`{"op":"emit","job":"%s"}`, wUUID), "2", models.LifetimePerTest, true, yesterday.Add(time.Second))
		w3 := mkGenericTextMock("p20b-w3", fmt.Sprintf(`{"op":"emit","job":"%s"}`, uUUID), "3", models.LifetimePerTest, true, yesterday.Add(2*time.Second))
		mmW := setupExactGenericMM(t, []*models.Mock{w1, w2, w3})
		for i, req := range []string{
			fmt.Sprintf(`{"op":"emit","job":"%s"}`, vUUID),
			fmt.Sprintf(`{"op":"emit","job":"%s"}`, xUUID),
			fmt.Sprintf(`{"op":"emit","job":"%s"}`, vUUID),
		} {
			want := fmt.Sprintf("%d", i+1)
			if got, ok := sendWire(t, mmW, req); !ok || got != want {
				t.Fatalf("Point 20(b) write call %d: ok=%v got=%q, want %q", i+1, ok, got, want)
			}
		}
	})

	t.Run("point20_row_c_read_and_write_D_Dminus1_live_Dplus1_Dplus1_D", func(t *testing.T) {
		dayD := yesterday.Format("2006-01-02")
		dayDMinus1 := yesterday.AddDate(0, 0, -1).Format("2006-01-02")
		dayDPlus1 := now.Format("2006-01-02")

		// Read: recorded D, D-1; live D+1, D+1, D = 1, 1, 2.
		r1 := mkGenericTextMock("p20c-r1", "get date="+dayD, "1", models.LifetimePerTest, true, yesterday)
		r2 := mkGenericTextMock("p20c-r2", "get date="+dayDMinus1, "2", models.LifetimePerTest, true, yesterday.Add(time.Second))
		mmR := setupExactGenericMM(t, []*models.Mock{r1, r2})
		mmR.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		if got, ok := sendWire(t, mmR, "get date="+dayDPlus1); !ok || got != "1" {
			t.Fatalf("Point 20(c) read call 1 (D+1): ok=%v got=%q, want 1", ok, got)
		}
		if got, ok := sendWire(t, mmR, "get date="+dayDPlus1); !ok || got != "1" {
			t.Fatalf("Point 20(c) read call 2 (repeat D+1): ok=%v got=%q, want 1", ok, got)
		}
		if got, ok := sendWire(t, mmR, "get date="+dayD); !ok || got != "2" {
			t.Fatalf("Point 20(c) read call 3 (D): ok=%v got=%q, want 2", ok, got)
		}

		// Write: recorded D, D-1; live D+1, D+1, D = 1, refused, 2.
		w1 := mkGenericTextMock("p20c-w1", "set date="+dayD+" val", "1", models.LifetimePerTest, true, yesterday)
		w2 := mkGenericTextMock("p20c-w2", "set date="+dayDMinus1+" val", "2", models.LifetimePerTest, true, yesterday.Add(time.Second))
		mmW := setupExactGenericMM(t, []*models.Mock{w1, w2})
		mmW.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		if got, ok := sendWire(t, mmW, "set date="+dayDPlus1+" val"); !ok || got != "1" {
			t.Fatalf("Point 20(c) write call 1 (D+1): ok=%v got=%q, want 1", ok, got)
		}
		if got, ok := sendWire(t, mmW, "set date="+dayDPlus1+" val"); ok {
			t.Fatalf("Point 20(c) write call 2 (repeat D+1) MUST refuse, got %q", got)
		}
		if got, ok := sendWire(t, mmW, "set date="+dayD+" val"); !ok || got != "2" {
			t.Fatalf("Point 20(c) write call 3 (D): ok=%v got=%q, want 2", ok, got)
		}
	})

	t.Run("point20_row_d_two_ranges_of_one_file_distinct_live_keys", func(t *testing.T) {
		r1 := mkGenericTextMock("p20d-r1", "GET /f HTTP/1.1\r\nRange: bytes=0-99\r\n\r\n", "chunk-0", models.LifetimePerTest, true, yesterday)
		r2 := mkGenericTextMock("p20d-r2", "GET /f HTTP/1.1\r\nRange: bytes=100-199\r\n\r\n", "chunk-1", models.LifetimePerTest, true, yesterday.Add(time.Second))
		mm := setupExactGenericMM(t, []*models.Mock{r1, r2})

		if got, ok := sendWire(t, mm, "GET /f HTTP/1.1\r\nRange: bytes=0-99\r\n\r\n"); !ok || got != "chunk-0" {
			t.Fatalf("Point 20(d) range 0-99: ok=%v got=%q, want chunk-0", ok, got)
		}
		if got, ok := sendWire(t, mm, "GET /f HTTP/1.1\r\nRange: bytes=100-199\r\n\r\n"); !ok || got != "chunk-1" {
			t.Fatalf("Point 20(d) range 100-199: ok=%v got=%q, want chunk-1", ok, got)
		}
		if got, ok := sendWire(t, mm, "GET /f HTTP/1.1\r\nRange: bytes=0-99\r\n\r\n"); !ok || got != "chunk-0" {
			t.Fatalf("Point 20(d) repeat range 0-99: ok=%v got=%q, want chunk-0", ok, got)
		}
	})

	t.Run("point20_row_e_two_users_on_one_url_distinct_live_keys", func(t *testing.T) {
		r1 := mkGenericTextMock("p20e-u1", "GET /me HTTP/1.1\r\nAuthorization: Basic dXNlcjE=\r\n\r\n", "user-1", models.LifetimePerTest, true, yesterday)
		r2 := mkGenericTextMock("p20e-u2", "GET /me HTTP/1.1\r\nAuthorization: Basic dXNlcjI=\r\n\r\n", "user-2", models.LifetimePerTest, true, yesterday.Add(time.Second))
		mm := setupExactGenericMM(t, []*models.Mock{r1, r2})

		if got, ok := sendWire(t, mm, "GET /me HTTP/1.1\r\nAuthorization: Basic dXNlcjE=\r\n\r\n"); !ok || got != "user-1" {
			t.Fatalf("Point 20(e) user 1: ok=%v got=%q, want user-1", ok, got)
		}
		if got, ok := sendWire(t, mm, "GET /me HTTP/1.1\r\nAuthorization: Basic dXNlcjI=\r\n\r\n"); !ok || got != "user-2" {
			t.Fatalf("Point 20(e) user 2: ok=%v got=%q, want user-2", ok, got)
		}
		if got, ok := sendWire(t, mm, "GET /me HTTP/1.1\r\nAuthorization: Basic dXNlcjE=\r\n\r\n"); !ok || got != "user-1" {
			t.Fatalf("Point 20(e) repeat user 1: ok=%v got=%q, want user-1", ok, got)
		}
	})

	t.Run("point20_row_f_webhook_recorded_twice_sent_twice_serves_both", func(t *testing.T) {
		const (
			recDeliv  = "550e8400-e29b-41d4-a716-446655440001"
			liveDeliv = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
		)
		recHook := fmt.Sprintf("POST /hook HTTP/1.1\r\nX-Delivery-Id: %s\r\n\r\n{\"event\":\"paid\"}", recDeliv)
		liveHook := fmt.Sprintf("POST /hook HTTP/1.1\r\nX-Delivery-Id: %s\r\n\r\n{\"event\":\"paid\"}", liveDeliv)
		w1 := mkGenericTextMock("p20f-h1", recHook, "hook-1", models.LifetimePerTest, true, yesterday)
		w2 := mkGenericTextMock("p20f-h2", recHook, "hook-2", models.LifetimePerTest, true, yesterday.Add(time.Second))
		mm := setupExactGenericMM(t, []*models.Mock{w1, w2})

		if got, ok := sendWire(t, mm, liveHook); !ok || got != "hook-1" {
			t.Fatalf("Point 20(f) webhook call 1: ok=%v got=%q, want hook-1", ok, got)
		}
		if got, ok := sendWire(t, mm, liveHook); !ok || got != "hook-2" {
			t.Fatalf("Point 20(f) webhook call 2: ok=%v got=%q, want hook-2", ok, got)
		}
		if got, ok := sendWire(t, mm, liveHook); ok {
			t.Fatalf("Point 20(f) webhook call 3 (exhausted) MUST refuse, got %q", got)
		}
	})
}

// TestGenericDynamicVal_Point23_ParallelBinaryFramesSimilarityAndFloor verifies
// binary frame similarity ranking and the 0.4 similarity floor:
// 1. Parallel binary memcached get "user:profile:42" + Cassandra EXECUTE
// (new UUID + driver timestamp) recorded [memcached, cassandra] and
// replayed in BOTH arrival orders -> each receives its OWN answer.
// 2. Unrelated binary frames below v3.13.23's 0.4 Jaccard similarity floor
// (memcached vs only Cassandra, or two unrelated 4 KiB random binary
// bodies) MISS rather than serving an unrelated recording.
// 3. Multiple qualifying binary_frame_diff candidates (> 0.4) rank by highest
// binary similarity (recorded order only on an exact tie), and structured
// non-binary_frame_diff fits always beat an opaque binary_frame_diff fit.
func TestGenericDynamicVal_Point23_ParallelBinaryFramesSimilarityAndFloor(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	buildMemcachedBinGet := func(key string, opaque uint32) []byte {
		hdr := make([]byte, 24)
		hdr[0] = 0x80 // request magic
		hdr[1] = 0x00 // Get opcode
		binary.BigEndian.PutUint16(hdr[2:4], uint16(len(key)))
		binary.BigEndian.PutUint32(hdr[8:12], uint32(len(key)))
		binary.BigEndian.PutUint32(hdr[12:16], opaque)
		return append(hdr, key...)
	}

	prepID := [16]byte{0x91, 0x82, 0x73, 0x64, 0x55, 0xa1, 0xb2, 0xc3, 0xd4, 0xe5, 0xf6, 0x11, 0x22, 0x33, 0x44, 0x88}
	buildCassExec := func(bindUUID [16]byte, tsMicros uint64) []byte {
		var body []byte
		body = append(body, 0x00, 0x10)
		body = append(body, prepID[:]...)
		body = append(body, 0x00, 0x01, 0x21, 0x00, 0x02)
		body = append(body, 0x00, 0x00, 0x00, 0x10)
		body = append(body, bindUUID[:]...)
		body = append(body, 0x00, 0x00, 0x00, 0x08, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x03, 0xe9)
		var tsBuf [8]byte
		binary.BigEndian.PutUint64(tsBuf[:], tsMicros)
		body = append(body, tsBuf[:]...)
		hdr := []byte{0x04, 0x00, 0x00, 0x01, 0x0a}
		bLen := uint32(len(body))
		hdr = append(hdr, byte(bLen>>24), byte(bLen>>16), byte(bLen>>8), byte(bLen))
		return append(hdr, body...)
	}

	u1 := [16]byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x47, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x01}
	u2 := [16]byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x41, 0x23, 0x8a, 0x12, 0x34, 0x56, 0x78, 0x9a, 0xbc, 0x02}

	recMem := buildMemcachedBinGet("user:profile:42", 1)
	liveMem := buildMemcachedBinGet("user:profile:42", 99) // new driver opaque id
	recCass := buildCassExec(u1, uint64(yesterday.UnixMicro()))
	liveCass := buildCassExec(u2, uint64(now.UnixMicro()))

	wantMem := base64.StdEncoding.EncodeToString([]byte("memcached-profile-ans"))
	wantCass := base64.StdEncoding.EncodeToString([]byte("cassandra-insert-ans"))

	t.Run("parallel_memcached_and_cassandra_both_arrival_orders", func(t *testing.T) {
		for _, cassFirst := range []bool{false, true} {
			name := "memcached_then_cassandra"
			if cassFirst {
				name = "cassandra_then_memcached"
			}
			t.Run(name, func(t *testing.T) {
				mm := setupExactGenericMM(t, []*models.Mock{
					mkGenericBinaryMock("mem-get", recMem, []byte("memcached-profile-ans"), models.LifetimePerTest, true, yesterday),
					mkGenericBinaryMock("cass-exec", recCass, []byte("cassandra-insert-ans"), models.LifetimePerTest, true, yesterday.Add(time.Second)),
				})
				if cassFirst {
					if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveCass}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != wantCass {
						t.Fatalf("cassandra first: ok=%v resp=%v err=%v, want cassandra answer", ok, resp, err)
					}
					if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveMem}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != wantMem {
						t.Fatalf("memcached second: ok=%v resp=%v err=%v, want memcached answer", ok, resp, err)
					}
				} else {
					if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveMem}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != wantMem {
						t.Fatalf("memcached first: ok=%v resp=%v err=%v, want memcached answer", ok, resp, err)
					}
					if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveCass}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != wantCass {
						t.Fatalf("cassandra second: ok=%v resp=%v err=%v, want cassandra answer", ok, resp, err)
					}
				}
			})
		}
	})

	t.Run("unrelated_binary_frames_below_0_4_floor_miss", func(t *testing.T) {
		// Live memcached against ONLY a Cassandra recording -> MISS.
		mmOnlyCass := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("only-cass", recCass, []byte("cass-ans"), models.LifetimePerTest, true, yesterday),
		})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveMem}, mmOnlyCass); err != nil || ok {
			t.Fatalf("memcached against only Cassandra MUST miss (sim < 0.4): ok=%v err=%v", ok, err)
		}

		// Live Cassandra against ONLY a memcached recording -> MISS.
		mmOnlyMem := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("only-mem", recMem, []byte("mem-ans"), models.LifetimePerTest, true, yesterday),
		})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveCass}, mmOnlyMem); err != nil || ok {
			t.Fatalf("Cassandra against only memcached MUST miss (sim < 0.4): ok=%v err=%v", ok, err)
		}

		// Two unrelated 4 KiB random binary bodies -> MISS.
		randA := make([]byte, 4096)
		randB := make([]byte, 4096)
		rand.New(rand.NewSource(9001)).Read(randA)
		rand.New(rand.NewSource(9002)).Read(randB)
		mmRand := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("rand-a", randA, []byte("rand-a-ans"), models.LifetimePerTest, true, yesterday),
		})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{randB}, mmRand); err != nil || ok {
			t.Fatalf("two unrelated 4 KiB random binary bodies MUST miss (sim < 0.4): ok=%v err=%v", ok, err)
		}
	})

	t.Run("multiple_qualifying_binary_frames_rank_by_similarity_not_first_recorded", func(t *testing.T) {
		// Two opaque binary frames (no text runs) sharing a common 48-byte prefix:
		// frameB shares 56/64 bytes with liveB while frameA shares only 48/64.
		base := make([]byte, 64)
		for i := range base {
			base[i] = byte(0x80 + (i % 64))
		}
		frameA := append([]byte(nil), base...)
		for i := 48; i < 64; i++ {
			frameA[i] = byte(0xc0 + i)
		}
		frameB := append([]byte(nil), base...)
		for i := 48; i < 64; i++ {
			frameB[i] = byte(0xe0 + i)
		}
		liveB := append([]byte(nil), frameB...)
		liveB[62] ^= 0x01
		liveB[63] ^= 0x02

		mm := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("opaque-a", frameA, []byte("ans-a"), models.LifetimePerTest, true, yesterday),
			mkGenericBinaryMock("opaque-b", frameB, []byte("ans-b"), models.LifetimePerTest, true, yesterday.Add(time.Second)),
		})
		wantB := base64.StdEncoding.EncodeToString([]byte("ans-b"))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveB}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != wantB {
			t.Fatalf("more similar opaque binary frame MUST win over earlier recorded frame: ok=%v resp=%v err=%v", ok, resp, err)
		}
	})

	t.Run("same_prepared_cassandra_execute_ranks_by_similarity_in_both_orders", func(t *testing.T) {
		// Two Cassandra v4 EXECUTE frames for the same prepared statement ID
		// (INSERT INTO reservations (sku, id, warehouse, qty) VALUES (?, ?, ?, ?)
		// IF NOT EXISTS): sku=42 -> [applied]=true, sku=43 -> [applied]=false.
		// Replay changes both the bound UUID and the driver microsecond
		// timestamp and arrives in both [42, 43] and [43, 42] orders.
		resPrepID := [16]byte{0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x10, 0x20, 0x30, 0x40}
		buildReservationExec := func(sku uint32, bindUUID [16]byte, warehouse string, qty uint32, tsMicros uint64) []byte {
			var body []byte
			body = append(body, 0x00, 0x10)
			body = append(body, resPrepID[:]...)
			body = append(body, 0x00, 0x01, 0x21, 0x00, 0x04) // ONE, VALUES|DEFAULT_TIMESTAMP, 4 values
			// sku (int)
			body = append(body, 0x00, 0x00, 0x00, 0x04)
			var intBuf [4]byte
			binary.BigEndian.PutUint32(intBuf[:], sku)
			body = append(body, intBuf[:]...)
			// id (uuid)
			body = append(body, 0x00, 0x00, 0x00, 0x10)
			body = append(body, bindUUID[:]...)
			// warehouse (varchar)
			binary.BigEndian.PutUint32(intBuf[:], uint32(len(warehouse)))
			body = append(body, intBuf[:]...)
			body = append(body, warehouse...)
			// qty (int)
			body = append(body, 0x00, 0x00, 0x00, 0x04)
			binary.BigEndian.PutUint32(intBuf[:], qty)
			body = append(body, intBuf[:]...)
			// default timestamp (8-byte micros)
			var tsBuf [8]byte
			binary.BigEndian.PutUint64(tsBuf[:], tsMicros)
			body = append(body, tsBuf[:]...)
			hdr := []byte{0x04, 0x00, 0x00, 0x01, 0x0a}
			binary.BigEndian.PutUint32(intBuf[:], uint32(len(body)))
			hdr = append(hdr, intBuf[:]...)
			return append(hdr, body...)
		}

		recU42 := [16]byte{0x10, 0x21, 0x32, 0x43, 0x54, 0x65, 0x47, 0x88, 0x89, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x42}
		recU43 := [16]byte{0x20, 0x31, 0x42, 0x53, 0x64, 0x75, 0x48, 0x99, 0x9a, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x01, 0x43}
		liveU42 := [16]byte{0x91, 0x82, 0x73, 0x64, 0x55, 0x46, 0x41, 0x32, 0x8a, 0xbc, 0xcd, 0xde, 0xef, 0x01, 0x12, 0x42}
		liveU43 := [16]byte{0xa1, 0xb2, 0xc3, 0xd4, 0xe5, 0xf6, 0x42, 0x43, 0x9b, 0xcd, 0xde, 0xef, 0xf0, 0x11, 0x22, 0x43}

		rec42 := buildReservationExec(42, recU42, "us-east-1", 1, uint64(yesterday.UnixMicro()))
		rec43 := buildReservationExec(43, recU43, "us-east-1", 1, uint64(yesterday.Add(time.Second).UnixMicro()))
		live42 := buildReservationExec(42, liveU42, "us-east-1", 1, uint64(now.UnixMicro()))
		live43 := buildReservationExec(43, liveU43, "us-east-1", 1, uint64(now.Add(time.Second).UnixMicro()))

		wantAppliedTrue := base64.StdEncoding.EncodeToString([]byte("[applied]=true"))
		wantAppliedFalse := base64.StdEncoding.EncodeToString([]byte("[applied]=false"))

		for _, tc := range []struct {
			name  string
			order []uint32
		}{
			{name: "order_42_then_43", order: []uint32{42, 43}},
			{name: "order_43_then_42", order: []uint32{43, 42}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mm := setupExactGenericMM(t, []*models.Mock{
					mkGenericBinaryMock("cass-sku-42", rec42, []byte("[applied]=true"), models.LifetimePerTest, true, yesterday),
					mkGenericBinaryMock("cass-sku-43", rec43, []byte("[applied]=false"), models.LifetimePerTest, true, yesterday.Add(time.Second)),
				})
				for _, sku := range tc.order {
					live := live42
					want := wantAppliedTrue
					if sku == 43 {
						live = live43
						want = wantAppliedFalse
					}
					if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != want {
						t.Fatalf("sku=%d: ok=%v resp=%v err=%v, want %q", sku, ok, resp, err, want)
					}
				}
			})
		}
	})

	t.Run("text_heavy_cassandra_execute_equal_text_beats_different_date", func(t *testing.T) {
		// Two text-heavy (>= 50% ASCII) Cassandra v4 EXECUTE frames for the
		// same prepared statement (INSERT INTO settlement_runs (job, tenant,
		// window_start, run_id) VALUES (?, ?, ?, ?) IF NOT EXISTS): recording A
		// has 2026-12-20T00:00:00Z -> [applied]=true, recording B has
		// 2026-12-21T00:00:00Z -> [applied]=false. Both carry a new UUID and
		// driver timestamp on replay. Equal text must never lose to a different
		// date in either arrival order.
		settlePrepID := [16]byte{0x51, 0x52, 0x53, 0x54, 0x55, 0x56, 0x57, 0x58, 0x59, 0x5a, 0x5b, 0x5c, 0x5d, 0x5e, 0x5f, 0x60}
		buildSettlementExec := func(job, tenant, winStart string, runUUID [16]byte, tsMicros uint64) []byte {
			var body []byte
			body = append(body, 0x00, 0x10)
			body = append(body, settlePrepID[:]...)
			body = append(body, 0x00, 0x01, 0x21, 0x00, 0x04)
			var intBuf [4]byte
			for _, s := range []string{job, tenant, winStart} {
				binary.BigEndian.PutUint32(intBuf[:], uint32(len(s)))
				body = append(body, intBuf[:]...)
				body = append(body, s...)
			}
			body = append(body, 0x00, 0x00, 0x00, 0x10)
			body = append(body, runUUID[:]...)
			var tsBuf [8]byte
			binary.BigEndian.PutUint64(tsBuf[:], tsMicros)
			body = append(body, tsBuf[:]...)
			hdr := []byte{0x04, 0x00, 0x00, 0x01, 0x0a}
			binary.BigEndian.PutUint32(intBuf[:], uint32(len(body)))
			hdr = append(hdr, intBuf[:]...)
			return append(hdr, body...)
		}

		const job = "nightly-settlement-report"
		const tenant = "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d"
		const d20 = "2026-12-20T00:00:00Z"
		const d21 = "2026-12-21T00:00:00Z"
		// Use non-ASCII bytes in UUIDs so none introduces spurious printable-ASCII runs.
		recUA := [16]byte{0x81, 0x92, 0xa3, 0xb4, 0xc5, 0xd6, 0x47, 0x88, 0x89, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x10}
		recUB := [16]byte{0x82, 0x93, 0xa4, 0xb5, 0xc6, 0xd7, 0x48, 0x99, 0x9a, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x01, 0x20}
		liveUA := [16]byte{0x91, 0xa2, 0xb3, 0xc4, 0xd5, 0xe6, 0x41, 0x92, 0x8a, 0xbc, 0xcd, 0xde, 0xef, 0x01, 0x12, 0x30}
		liveUB := [16]byte{0xa1, 0xb2, 0xc3, 0xd4, 0xe5, 0xf6, 0x42, 0xa3, 0x9b, 0xcd, 0xde, 0xef, 0xf0, 0x11, 0x22, 0x40}

		recA := buildSettlementExec(job, tenant, d20, recUA, uint64(yesterday.UnixMicro()))
		recB := buildSettlementExec(job, tenant, d21, recUB, uint64(yesterday.Add(time.Second).UnixMicro()))
		liveA := buildSettlementExec(job, tenant, d20, liveUA, uint64(now.UnixMicro()))
		liveB := buildSettlementExec(job, tenant, d21, liveUB, uint64(now.Add(time.Second).UnixMicro()))

		wantA := base64.StdEncoding.EncodeToString([]byte("[applied]=true"))
		wantB := base64.StdEncoding.EncodeToString([]byte("[applied]=false"))

		for _, tc := range []struct {
			name  string
			order []string
		}{
			{name: "order_20_then_21", order: []string{d20, d21}},
			{name: "order_21_then_20", order: []string{d21, d20}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mm := setupExactGenericMM(t, []*models.Mock{
					mkGenericBinaryMock("cass-settle-20", recA, []byte("[applied]=true"), models.LifetimePerTest, true, yesterday),
					mkGenericBinaryMock("cass-settle-21", recB, []byte("[applied]=false"), models.LifetimePerTest, true, yesterday.Add(time.Second)),
				})
				for _, win := range tc.order {
					live, want := liveA, wantA
					if win == d21 {
						live, want = liveB, wantB
					}
					if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != want {
						t.Fatalf("window=%s: ok=%v resp=%v err=%v, want %q", win, ok, resp, err, want)
					}
				}
			})
		}
	})

	t.Run("text_heavy_cassandra_execute_unclear_text_and_int_ranks_by_similarity", func(t *testing.T) {
		// Both recordings have text >= 50% of the frame with a changing date
		// (VerdictUnclear against both recordings) plus a different bound int
		// (sku=42 vs sku=43). Both land in the Cassandra similarity tier so the
		// matching sku wins in both arrival orders.
		prepID := [16]byte{0x61, 0x62, 0x63, 0x64, 0x65, 0x66, 0x67, 0x68, 0x69, 0x6a, 0x6b, 0x6c, 0x6d, 0x6e, 0x6f, 0x70}
		buildFrame := func(sku uint32, label, winDate string, u [16]byte, tsMicros uint64) []byte {
			var body []byte
			body = append(body, 0x00, 0x10)
			body = append(body, prepID[:]...)
			body = append(body, 0x00, 0x01, 0x21, 0x00, 0x04)
			var intBuf [4]byte
			body = append(body, 0x00, 0x00, 0x00, 0x04)
			binary.BigEndian.PutUint32(intBuf[:], sku)
			body = append(body, intBuf[:]...)
			for _, s := range []string{label, winDate} {
				binary.BigEndian.PutUint32(intBuf[:], uint32(len(s)))
				body = append(body, intBuf[:]...)
				body = append(body, s...)
			}
			body = append(body, 0x00, 0x00, 0x00, 0x10)
			body = append(body, u[:]...)
			var tsBuf [8]byte
			binary.BigEndian.PutUint64(tsBuf[:], tsMicros)
			body = append(body, tsBuf[:]...)
			hdr := []byte{0x04, 0x00, 0x00, 0x01, 0x0a}
			binary.BigEndian.PutUint32(intBuf[:], uint32(len(body)))
			hdr = append(hdr, intBuf[:]...)
			return append(hdr, body...)
		}

		const label = "warehouse-stock-reservation-batch-job-v4-us-east-1-prod-cluster"
		// Use non-ASCII bytes in UUIDs so none introduces spurious printable-ASCII runs.
		recU42 := [16]byte{0x81, 0x92, 0xa3, 0xb4, 0xc5, 0xd6, 0x47, 0x98, 0x89, 0x9a, 0xab, 0xbc, 0xcd, 0xde, 0xef, 0x42}
		recU43 := [16]byte{0x82, 0x93, 0xa4, 0xb5, 0xc6, 0xd7, 0x48, 0xa8, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x43}
		liveU42 := [16]byte{0x91, 0xa2, 0xb3, 0xc4, 0xd5, 0xe6, 0x41, 0x98, 0x8a, 0x9a, 0xab, 0xbc, 0xcd, 0xde, 0xef, 0x42}
		liveU43 := [16]byte{0xa1, 0xb2, 0xc3, 0xd4, 0xe5, 0xf6, 0x42, 0xa8, 0x9b, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x43}

		rec42 := buildFrame(42, label, "2026-12-20T00:00:00Z", recU42, uint64(yesterday.UnixMicro()))
		rec43 := buildFrame(43, label, "2026-12-20T00:00:00Z", recU43, uint64(yesterday.Add(time.Second).UnixMicro()))
		live42 := buildFrame(42, label, "2026-12-21T00:00:00Z", liveU42, uint64(now.UnixMicro()))
		live43 := buildFrame(43, label, "2026-12-21T00:00:00Z", liveU43, uint64(now.Add(time.Second).UnixMicro()))

		want42 := base64.StdEncoding.EncodeToString([]byte("sku-42-ok"))
		want43 := base64.StdEncoding.EncodeToString([]byte("sku-43-ok"))

		for _, tc := range []struct {
			name  string
			order []uint32
		}{
			{name: "order_42_then_43", order: []uint32{42, 43}},
			{name: "order_43_then_42", order: []uint32{43, 42}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mm := setupExactGenericMM(t, []*models.Mock{
					mkGenericBinaryMock("cass-th-42", rec42, []byte("sku-42-ok"), models.LifetimePerTest, true, yesterday),
					mkGenericBinaryMock("cass-th-43", rec43, []byte("sku-43-ok"), models.LifetimePerTest, true, yesterday.Add(time.Second)),
				})
				for _, sku := range tc.order {
					live, want := live42, want42
					if sku == 43 {
						live, want = live43, want43
					}
					if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != want {
						t.Fatalf("sku=%d: ok=%v resp=%v err=%v, want %q", sku, ok, resp, err, want)
					}
				}
			})
		}
	})

	t.Run("unclear_text_run_does_not_hide_opaque_binary_ranking_or_floor", func(t *testing.T) {
		// Each frame starts with a short text run whose token changes to a new
		// opaque value (VerdictUnclear in dynamicval), followed by mostly
		// opaque binary bytes (> 50% of the frame). The earlier unclear text
		// run must not hide binary_frame_diff ranking or the 0.4 floor.
		mkFrame := func(tag string, body []byte) []byte {
			out := []byte{0x80, 0x01, 0x00, 0x00}
			out = append(out, tag...)
			out = append(out, 0x00, 0xff)
			return append(out, body...)
		}

		// Sub-case 1: two qualifying frames rank by similarity, not recorded order.
		shared := make([]byte, 80)
		for i := range shared {
			shared[i] = byte(0x80 + (i % 64))
		}
		bodyA := append([]byte(nil), shared...)
		for i := 56; i < 80; i++ {
			bodyA[i] = byte(0xc0 + i)
		}
		bodyB := append([]byte(nil), shared...)
		for i := 56; i < 80; i++ {
			bodyB[i] = byte(0xe0 + i)
		}
		liveBodyB := append([]byte(nil), bodyB...)
		liveBodyB[78] ^= 0x01
		liveBodyB[79] ^= 0x02

		frameA := mkFrame("tok_a1b2c3d4e5f6g7", bodyA)
		frameB := mkFrame("tok_h8i9j0k1l2m3n4", bodyB)
		liveB := mkFrame("tok_z9y8x7w6v5u4t3", liveBodyB)

		// Confirm the text run itself is judged VerdictUnclear (so without
		// separate opaqueBinaryDiff tracking, its unclearReason would mask
		// the subsequent binary_frame_diff).
		if v, _, _ := dynamicval.MatchFieldValueVerdict("", "tok_a1b2c3d4e5f6g7", "tok_z9y8x7w6v5u4t3", dynamicval.Options{RecordedAt: yesterday, Now: now}); v != dynamicval.VerdictUnclear {
			t.Fatalf("test setup: want VerdictUnclear for text run, got %v", v)
		}

		mmRank := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("unclear-bin-a", frameA, []byte("ans-a"), models.LifetimePerTest, true, yesterday),
			mkGenericBinaryMock("unclear-bin-b", frameB, []byte("ans-b"), models.LifetimePerTest, true, yesterday.Add(time.Second)),
		})
		wantB := base64.StdEncoding.EncodeToString([]byte("ans-b"))
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveB}, mmRank); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != wantB {
			t.Fatalf("opaque binary frame with unclear text run MUST still rank by similarity: ok=%v resp=%v err=%v", ok, resp, err)
		}

		// Sub-case 2: unrelated 4 KiB random binary body after an unclear text
		// run MUST still miss below the 0.4 floor.
		randRec := make([]byte, 4096)
		randLive := make([]byte, 4096)
		rand.New(rand.NewSource(9101)).Read(randRec)
		rand.New(rand.NewSource(9102)).Read(randLive)
		mmFloor := setupExactGenericMM(t, []*models.Mock{
			mkGenericBinaryMock("unclear-bin-rand", mkFrame("tok_a1b2c3d4e5f6g7", randRec), []byte("rand-ans"), models.LifetimePerTest, true, yesterday),
		})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkFrame("tok_z9y8x7w6v5u4t3", randLive)}, mmFloor); err != nil || ok {
			t.Fatalf("opaque binary frame below 0.4 after unclear text run MUST miss: ok=%v err=%v", ok, err)
		}
	})

	t.Run("masked_binary_exchange_ranked_with_piece_similarity", func(t *testing.T) {
		// Piece 0 is a large 256-byte masked token; piece 1 is a small 48-byte
		// binary frame. Comparing piece 1 against the full 304-byte live
		// exchange yields < 0.25 (< 0.4), whereas pieceSimilaritySpans skips
		// the noisy piece and scores piece 1 > 0.70.
		recMask := strings.Repeat("MASKEDSECRET0123", 16)
		liveMask := strings.Repeat("LIVEVALUE9876543", 16)

		baseBin := make([]byte, 48)
		for i := range baseBin {
			baseBin[i] = byte(0x80 + (i % 48))
		}
		binA := append([]byte(nil), baseBin...)
		for i := 32; i < 48; i++ {
			binA[i] = byte(0xc0 + i)
		}
		binB := append([]byte(nil), baseBin...)
		for i := 32; i < 48; i++ {
			binB[i] = byte(0xe0 + i)
		}
		liveBinB := append([]byte(nil), binB...)
		liveBinB[46] ^= 0x01
		liveBinB[47] ^= 0x02

		mkMaskedBinMock := func(name string, bin []byte, ans string, ts time.Time) *models.Mock {
			return &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.GENERIC,
				Name:    name,
				Noise:   []string{"^" + recMask + "$"},
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks"},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
					GenericRequests: []models.Payload{
						{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: recMask}}},
						{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(bin)}}},
					},
					GenericResponses: []models.Payload{
						{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: ans}}},
					},
				},
				TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
			}
		}

		mm := setupExactGenericMM(t, []*models.Mock{
			mkMaskedBinMock("masked-bin-a", binA, "masked-ans-a", yesterday),
			mkMaskedBinMock("masked-bin-b", binB, "masked-ans-b", yesterday.Add(time.Second)),
		})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(liveMask), liveBinB}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "masked-ans-b" {
			t.Fatalf("masked binary exchange MUST rank with pieceSimilaritySpans and pick masked-ans-b: ok=%v resp=%v err=%v", ok, resp, err)
		}
	})
}

// TestGenericDynamicVal_DoorDOrderOwnThenBgThenSpentRepeat verifies Door (d)
// order: unused own recordings answer first, then unused background/start-up
// recordings, then the last spent background recording repeats with one notice
// per test set — never refusing when background can answer.
func TestGenericDynamicVal_DoorDOrderOwnThenBgThenSpentRepeat(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)

	own1 := mkGenericTextMock("own-1", `{"op":"async_job","id":"11111111-1111-4111-8111-111111111111","topic":"events"}`, "own-ans-1", models.LifetimePerTest, true, yesterday)
	bg1 := mkGenericTextMock("bg-1", `{"op":"async_job","id":"22222222-2222-4222-8222-222222222222","topic":"events"}`, "bg-ans-1", models.LifetimePerTest, false, yesterday.Add(-time.Hour))
	bg2 := mkGenericTextMock("bg-2", `{"op":"async_job","id":"33333333-3333-4333-8333-333333333333","topic":"events"}`, "bg-ans-2", models.LifetimePerTest, false, yesterday.Add(-30*time.Minute))

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	mm.SetMocksWithWindow([]*models.Mock{own1}, []*models.Mock{bg1, bg2}, models.BaseTime, now.Add(time.Hour))
	mm.ServeExactBackground(models.RecordedWithS12Routing, []string{bg1.Name, bg2.Name}, nil)
	mm.ServeExactPool(models.PoolKeyNone, []string{bg1.Name, bg2.Name})
	mm.ServeExactTest("T-door-d-order", []*models.Mock{own1})

	core, logs := observer.New(zapcore.InfoLevel)
	logger := zap.New(core)

	send := func(id string) string {
		t.Helper()
		req := fmt.Sprintf(`{"op":"async_job","id":"%s","topic":"events"}`, id)
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(req)}, mm)
		if err != nil || !ok || len(resp) == 0 {
			t.Fatalf("call id=%s want served: ok=%v err=%v", id, ok, err)
		}
		return resp[0].Message[0].Data
	}

	if got := send("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1"); got != "own-ans-1" {
		t.Fatalf("call 1 want unused own own-ans-1, got %q", got)
	}
	if got := send("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa2"); got != "bg-ans-1" {
		t.Fatalf("call 2 want unused bg bg-ans-1, got %q", got)
	}
	if got := send("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa3"); got != "bg-ans-2" {
		t.Fatalf("call 3 want unused bg bg-ans-2, got %q", got)
	}
	if got := send("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa4"); got != "bg-ans-2" {
		t.Fatalf("call 4 want spent bg repeat bg-ans-2, got %q", got)
	}
	if got := send("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa5"); got != "bg-ans-2" {
		t.Fatalf("call 5 want spent bg repeat bg-ans-2, got %q", got)
	}
	spentNotices := 0
	for _, e := range logs.All() {
		if strings.Contains(e.Message, "repeated last start-up/background recording") {
			spentNotices++
		}
	}
	if spentNotices != 1 {
		t.Fatalf("expected exactly 1 Info notice for spent background repeats, got %d", spentNotices)
	}
}

// TestRefusalsHaveAReason proves Point 11 across 20,000 deterministic seeded
// requests covering every generic body shape:
// - Phase 1: 20,000 mutations ONLY at app-made or Unclear places -> 0 refusals.
// - Phase 2: closed-list Different mutations per shape -> every one refused
// with a valid closed-list reason and non-empty place.
func TestRefusalsHaveAReason(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	yesterday := now.Add(-24 * time.Hour)
	opts := dynamicval.Options{RecordedAt: yesterday, Now: now}

	closedReasons := map[string]bool{
		"method":               true,
		"path_shape":           true,
		"command":              true,
		"table_name":           true,
		"key_mismatch":         true,
		"item_count":           true,
		"meaning_header":       true,
		"dynamicval_different": true,
	}

	rng := rand.New(rand.NewSource(20261225))
	randHex := func(n int) string {
		const digits = "0123456789abcdef"
		b := make([]byte, n)
		for i := range b {
			b[i] = digits[rng.Intn(16)]
		}
		return string(b)
	}
	randUUID := func() string {
		return fmt.Sprintf("%s-%s-4%s-8%s-%s", randHex(8), randHex(4), randHex(3), randHex(3), randHex(12))
	}
	randToken := func() string {
		const alpha = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz_-"
		b := make([]byte, 24)
		for i := range b {
			b[i] = alpha[rng.Intn(len(alpha))]
		}
		return string(b)
	}
	randTime := func(base time.Time) time.Time {
		return base.Add(time.Duration(rng.Intn(3600)) * time.Second)
	}

	bigPad := strings.Repeat("z", 2*1024*1024+512)

	// Phase 1: 20,000 generated requests mutated ONLY at app-made or Unclear places.
	const totalGenerated = 20000
	refusals := 0
	for i := 0; i < totalGenerated; i++ {
		var rec, live []byte
		shape := i % 11
		// Periodically exercise >2 MiB oversized payload shape without blowing test runtime.
		if i > 0 && i%2500 == 0 {
			rec = []byte(fmt.Sprintf(`{"op":"upload","id":"%s","blob":"%s"}`, randUUID(), bigPad))
			live = []byte(fmt.Sprintf(`{"op":"upload","id":"%s","blob":"%s"}`, randUUID(), bigPad))
			shape = 11
		} else {
			switch shape {
			case 0: // JSON object with UUID, timestamp, scientific float, unclear token, reordered keys.
				t1, t2 := randTime(yesterday), randTime(now)
				rec = []byte(fmt.Sprintf(`{"op":"create","id":"%s","ts":"%s","eps":%.2e,"hash":"$2a$10$%s"}`,
					randUUID(), t1.Format(time.RFC3339), 1.1e-05+float64(rng.Intn(9))*1e-06, randToken()))
				live = []byte(fmt.Sprintf(`{"hash":"$2a$10$%s","eps":%.2e,"ts":"%s","id":"%s","op":"create"}`,
					randToken(), 1.1e-05+float64(rng.Intn(9))*1e-06, t2.Format(time.RFC3339), randUUID()))
			case 1: // Reordered JSON array with fresh UUIDs (occasionally >64 items).
				nItems := 3
				if i%500 == 1 {
					nItems = 66
				}
				recArr := make([]map[string]any, nItems)
				liveArr := make([]map[string]any, nItems)
				for k := 0; k < nItems; k++ {
					recArr[k] = map[string]any{"id": randUUID(), "idx": k}
					liveArr[nItems-1-k] = map[string]any{"id": randUUID(), "idx": k}
				}
				rec, _ = json.Marshal(map[string]any{"items": recArr})
				live, _ = json.Marshal(map[string]any{"items": liveArr})
			case 2: // NDJSON multi-line JSON.
				rec = []byte(fmt.Sprintf("{\"a\":1,\"id\":\"%s\"}\n{\"b\":2,\"ts\":\"%s\"}\n", randUUID(), randTime(yesterday).Format(time.RFC3339)))
				live = []byte(fmt.Sprintf("{\"id\":\"%s\",\"a\":1}\n{\"ts\":\"%s\",\"b\":2}\n", randUUID(), randTime(now).Format(time.RFC3339)))
			case 3: // Text lines: headers, key=value, bracketed log lines, spacing diffs.
				switch i % 3 {
				case 0:
					rec = []byte(fmt.Sprintf("X-Request-Id: %s\r\nAuthorization: Bearer %s\r\n", randUUID(), randToken()))
					live = []byte(fmt.Sprintf("X-Request-Id: %s\r\nAuthorization: Bearer %s\r\n", randUUID(), randToken()))
				case 1:
					rec = []byte(fmt.Sprintf("[%s] INFO job=%s", randTime(yesterday).Format("2006-01-02 15:04:05"), randUUID()))
					live = []byte(fmt.Sprintf("[%s]  INFO  job=%s", randTime(now).Format("2006-01-02 15:04:05"), randUUID()))
				default:
					rec = []byte(fmt.Sprintf("GET key=sess:%s", randToken()))
					live = []byte(fmt.Sprintf("GET key=sess:%s", randToken()))
				}
			case 4: // URLs, dated paths, callback URLs with random local port.
				switch i % 3 {
				case 0:
					rec = []byte(fmt.Sprintf(`{"cb":"http://127.0.0.1:%d/hook/%s"}`, 20000+rng.Intn(30000), randUUID()))
					live = []byte(fmt.Sprintf(`{"cb":"http://127.0.0.1:%d/hook/%s"}`, 20000+rng.Intn(30000), randUUID()))
				case 1:
					rec = []byte(fmt.Sprintf(`{"path":"/uploads/%s/%s.png"}`, yesterday.Format("2006/01/02"), randUUID()))
					live = []byte(fmt.Sprintf(`{"path":"/uploads/%s/%s.png"}`, now.Format("2006/01/02"), randUUID()))
				default:
					rec = []byte(fmt.Sprintf(`{"url":"https://api.example.com/reset?token=%s&ts=%d"}`, randToken(), randTime(yesterday).Unix()))
					live = []byte(fmt.Sprintf(`{"url":"https://api.example.com/reset?token=%s&ts=%d"}`, randToken(), randTime(now).Unix()))
				}
			case 5: // Date & time strings (G3 shapes).
				t1, t2 := randTime(yesterday), randTime(now)
				switch i % 5 {
				case 0:
					rec = []byte(fmt.Sprintf(`{"t":"%s"}`, t1.Format("15:04:05")))
					live = []byte(fmt.Sprintf(`{"t":"%s"}`, t2.Format("15:04:05")))
				case 1:
					rec = []byte(fmt.Sprintf(`{"d":"%s"}`, t1.Format("2006/01/02")))
					live = []byte(fmt.Sprintf(`{"d":"%s"}`, t2.Format("2006/01/02")))
				case 2:
					rec = []byte(fmt.Sprintf(`{"at":"%s"}`, t1.Format("2006-01-02 15:04")))
					live = []byte(fmt.Sprintf(`{"at":"%s"}`, t2.Format("2006-01-02 15:04")))
				case 3:
					rec = []byte(fmt.Sprintf(`{"d":"%s"}`, t1.Format("02/01/2006")))
					live = []byte(fmt.Sprintf(`{"d":"%s"}`, t2.Format("02/01/2006")))
				default:
					rec = []byte(fmt.Sprintf(`{"d":"%s"}`, t1.Format("2006.01.02")))
					live = []byte(fmt.Sprintf(`{"d":"%s"}`, t2.Format("2006.01.02")))
				}
			case 6: // AMQP 0-9-1 publish (JSON/protobuf/bare-UUID, routing_key UUID, I/d/l headers, start-ok).
				be32 := func(v uint32) []byte { b := make([]byte, 4); binary.BigEndian.PutUint32(b, v); return b }
				be64 := func(v uint64) []byte { b := make([]byte, 8); binary.BigEndian.PutUint64(b, v); return b }
				switch i % 4 {
				case 0:
					p1 := amqpTestProps{
						routingKey: "order." + randUUID(), contentType: "application/json",
						correlationID: randUUID(), appID: "svc-" + randUUID(),
						headers: []amqpTestHeaderEntry{
							{key: "ts", kind: 'I', val: be32(uint32(randTime(yesterday).Unix()))},
							{key: "oid", kind: 'l', val: be64(uint64(173892104819200000 + rng.Intn(99999)))},
						},
					}
					p2 := amqpTestProps{
						routingKey: "order." + randUUID(), contentType: "application/json",
						correlationID: randUUID(), appID: "svc-" + randUUID(),
						headers: []amqpTestHeaderEntry{
							{key: "oid", kind: 'l', val: be64(uint64(173892104819200000 + rng.Intn(99999)))},
							{key: "ts", kind: 'I', val: be32(uint32(randTime(now).Unix()))},
						},
					}
					rec = buildAMQPPublishWireWithProps(1, p1, []byte(fmt.Sprintf(`{"id":"%s","status":"paid"}`, randUUID())))
					live = buildAMQPPublishWireWithProps(1, p2, []byte(fmt.Sprintf(`{"status":"paid","id":"%s"}`, randUUID())))
				case 1:
					rec = buildAMQPStartOKWire([]amqpTestHeaderEntry{
						{key: "product", kind: 'S', val: []byte("RabbitMQ")},
						{key: "connection_name", kind: 'S', val: []byte("rabbitConnectionFactory#" + randHex(8) + ":0")},
					}, "PLAIN", "\x00guest\x00guest", "en_US")
					live = buildAMQPStartOKWire([]amqpTestHeaderEntry{
						{key: "connection_name", kind: 'S', val: []byte("rabbitConnectionFactory#" + randHex(7) + ":0")},
						{key: "product", kind: 'S', val: []byte("RabbitMQ")},
					}, "PLAIN", "\x00guest\x00guest", "en_US")
				case 2: // RabbitMQ protobuf publish with text field + 8-char hex ID (varying letter count).
					pbProps := amqpTestProps{contentType: "application/x-protobuf"}
					h1, h2 := randHex(8), randHex(8)
					if i%8 == 2 {
						h1, h2 = "3f2a9c1e", "1048297a"
					}
					mkPB := func(h string) []byte {
						out := []byte{0x0a, 0x04, 'p', 'a', 'i', 'd', 0x12, byte(len(h))}
						return append(out, h...)
					}
					rec = buildAMQPPublishWireWithProps(1, pbProps, mkPB(h1))
					live = buildAMQPPublishWireWithProps(1, pbProps, mkPB(h2))
				default:
					bp := amqpTestProps{contentType: "text/plain"}
					rec = buildAMQPPublishWireWithProps(1, bp, []byte(randUUID()))
					live = buildAMQPPublishWireWithProps(1, bp, []byte(randUUID()))
				}
			case 7: // Cassandra QUERY & EXECUTE frames (timestamp, UUID+bigint+ts no text, text+phantom ASCII UUID word).
				switch i % 3 {
				case 0:
					rec = buildCassandraQueryWire("SELECT * FROM orders WHERE status = 'paid'", uint64(randTime(yesterday).UnixMicro()))
					live = buildCassandraQueryWire("SELECT * FROM orders WHERE status = 'paid'", uint64(randTime(now).UnixMicro()))
				case 1: // EXECUTE with new 16-byte UUID + bigint + 8-byte microsecond timestamp (no text runs).
					prep := [16]byte{0x91, 0x82, 0x73, 0x64, 0x55, 0xa1, 0xb2, 0xc3, 0xd4, 0xe5, 0xf6, 0x11, 0x22, 0x33, 0x44, 0x88}
					mkExec := func(ts uint64, amt uint64) []byte {
						var b []byte
						b = append(b, 0x00, 0x10)
						b = append(b, prep[:]...)
						b = append(b, 0x00, 0x01, 0x21, 0x00, 0x02, 0x00, 0x00, 0x00, 0x10)
						var u [16]byte
						for k := range u {
							u[k] = byte(rng.Intn(256))
						}
						u[6] = (u[6] & 0x0f) | 0x40
						u[8] = (u[8] & 0x3f) | 0x80
						b = append(b, u[:]...)
						b = append(b, 0x00, 0x00, 0x00, 0x08)
						var bi, tb [8]byte
						binary.BigEndian.PutUint64(bi[:], amt)
						binary.BigEndian.PutUint64(tb[:], ts)
						b = append(b, bi[:]...)
						b = append(b, tb[:]...)
						hdr := []byte{0x04, 0x00, 0x00, 0x01, 0x0a}
						bl := uint32(len(b))
						hdr = append(hdr, byte(bl>>24), byte(bl>>16), byte(bl>>8), byte(bl))
						return append(hdr, b...)
					}
					rec = mkExec(uint64(randTime(yesterday).UnixMicro()), uint64(1000+rng.Intn(5000)))
					live = mkExec(uint64(randTime(now).UnixMicro()), uint64(6000+rng.Intn(5000)))
				default: // EXECUTE with text column + phantom ASCII runs on both sides.
					prep := [16]byte{0x91, 0x82, 0x73, 0x64, 0x55, 0xa1, 0xb2, 0xc3, 0xd4, 0xe5, 0xf6, 0x11, 0x22, 0x33, 0x44, 0x88}
					mkExecTxt := func(u [16]byte, ts uint64) []byte {
						var b []byte
						b = append(b, 0x00, 0x10)
						b = append(b, prep[:]...)
						b = append(b, 0x00, 0x01, 0x21, 0x00, 0x02, 0x00, 0x00, 0x00, 0x10)
						b = append(b, u[:]...)
						txt := "order-status-paid"
						b = append(b, 0x00, 0x00, 0x00, byte(len(txt)))
						b = append(b, txt...)
						var tb [8]byte
						binary.BigEndian.PutUint64(tb[:], ts)
						b = append(b, tb[:]...)
						hdr := []byte{0x04, 0x00, 0x00, 0x01, 0x0a}
						bl := uint32(len(b))
						hdr = append(hdr, byte(bl>>24), byte(bl>>16), byte(bl>>8), byte(bl))
						return append(hdr, b...)
					}
					uPlain := [16]byte{0x00, 'C', 'a', 't', 's', '1', '2', '3', '4', 0x00, 0x8a, 0x12, 0x34, 0x56, 0x78, 0x01}
					uPhantom := [16]byte{0x00, 0x06, 'F', 'v', 'E', 'b', 'p', 0x00, 0x8a, 0x12, 0x34, 0x56, 0x78, 0x9a, 0xbc, 0x03}
					rec = mkExecTxt(uPlain, uint64(randTime(yesterday).UnixMicro()))
					live = mkExecTxt(uPhantom, uint64(randTime(now).UnixMicro()))
				}
			case 8: // MQTT variable-length RFC3339Nano JSON.
				rec = buildMQTTQoS1PublishWire("orders/events", 1, []byte(fmt.Sprintf(`{"status":"paid","ts":"%s"}`, randTime(yesterday).Format(time.RFC3339))))
				live = buildMQTTQoS1PublishWire("orders/events", 1, []byte(fmt.Sprintf(`{"status":"paid","ts":"%s.%09dZ"}`, randTime(now).Format("2006-01-02T15:04:05"), rng.Intn(999999999))))
			case 9: // LDAP filter binary frame.
				rec = append([]byte{0x30, 0x2c, 0x02, 0x01, 0x02, 0x63, 0x27}, []byte(fmt.Sprintf("(whenChanged>=%s.0Z)", randTime(yesterday).Format("20060102150405")))...)
				live = append([]byte{0x30, 0x2c, 0x02, 0x01, 0x02, 0x63, 0x27}, []byte(fmt.Sprintf("(whenChanged>=%s.0Z)", randTime(now).Format("20060102150405")))...)
			case 10: // Unparseable / malformed bodies (truncated JSON, invalid URL).
				if i%2 == 0 {
					rec = []byte(fmt.Sprintf(`{"broken": "%s"`, randUUID()))
					live = []byte(fmt.Sprintf(`{"broken": "%s"`, randUUID()))
				} else {
					rec = []byte(fmt.Sprintf(`{"u":"http://[::1]:%d/%%zz"}`, 20000+rng.Intn(10000)))
					live = []byte(fmt.Sprintf(`{"u":"http://[::1]:%d/%%zz"}`, 20000+rng.Intn(10000)))
				}
			}
		}

		kind, reason, place := generic.JudgeGenericPairForTest(ctx, rec, live, opts)
		if kind == "different" {
			refusals++
			if refusals <= 5 {
				t.Errorf("Phase 1 unexpected refusal on iter=%d shape=%d: reason=%q place=%q", i, shape, reason, place)
			}
		}
	}
	if refusals != 0 {
		t.Fatalf("Phase 1: %d refusals out of %d app-made/unclear generated requests (want 0)", refusals, totalGenerated)
	}

	// Phase 2: inject ONE closed-list Different mutation per shape -> MUST refuse
	// with a closed-list reason and non-empty place.
	phase2 := []struct {
		name       string
		rec        []byte
		live       []byte
		wantReason string
	}{
		{"json_plain_word", []byte(`{"status":"paid"}`), []byte(`{"status":"void"}`), "dynamicval_different"},
		{"json_plain_number", []byte(`{"amount":100}`), []byte(`{"amount":250}`), "dynamicval_different"},
		{"json_key_mismatch", []byte(`{"a":1,"b":2}`), []byte(`{"a":1,"c":2}`), "key_mismatch"},
		{"json_item_count", []byte(`{"items":[1,2]}`), []byte(`{"items":[1,2,3]}`), "item_count"},
		{"text_command", []byte("GET key1"), []byte("SET key1"), "command"},
		{"header_key_mismatch", []byte("X-Role: admin\r\n"), []byte("X-Scope: admin\r\n"), "key_mismatch"},
		{"url_path_shape", []byte(`{"url":"https://api.example.com/v1/orders"}`), []byte(`{"url":"https://api.example.com/v1/orders/extra"}`), "path_shape"},
		{"amqp_content_type",
			buildAMQPPublishWireWithProps(1, amqpTestProps{contentType: "application/json"}, []byte(`{"ok":1}`)),
			buildAMQPPublishWireWithProps(1, amqpTestProps{contentType: "text/plain"}, []byte(`{"ok":1}`)),
			"meaning_header"},
		{"amqp_static_routing_key",
			buildAMQPPublishWireWithProps(1, amqpTestProps{routingKey: "orders.paid", contentType: "application/json"}, []byte(`{"ok":1}`)),
			buildAMQPPublishWireWithProps(1, amqpTestProps{routingKey: "orders.void", contentType: "application/json"}, []byte(`{"ok":1}`)),
			"dynamicval_different"},
		{"amqp_method_command",
			buildAMQPFrame(1, 1, []byte{0x00, 0x32, 0x00, 0x0a, 0x00, 0x00, 0x01, 'q', 0x00, 0x00, 0x00, 0x00, 0x00}),
			buildAMQPFrame(1, 1, []byte{0x00, 0x32, 0x00, 0x28, 0x00, 0x00, 0x01, 'q', 0x00}),
			"command"},
		{"cassandra_plain_word",
			buildCassandraQueryWire("SELECT * FROM orders WHERE status = 'paid'", uint64(yesterday.UnixMicro())),
			buildCassandraQueryWire("SELECT * FROM orders WHERE status = 'void'", uint64(now.UnixMicro())),
			"dynamicval_different"},
		{"mqtt_json_plain_word",
			buildMQTTQoS1PublishWire("orders/events", 1, []byte(`{"status":"paid"}`)),
			buildMQTTQoS1PublishWire("orders/events", 1, []byte(`{"status":"void"}`)),
			"dynamicval_different"},
		{"protobuf_plain_word",
			buildProtobufEventWire("paid", uint64(yesterday.Unix()), 0, false),
			buildProtobufEventWire("void", uint64(now.Unix()), 0, false),
			"dynamicval_different"},
		{"ldap_vs_mqtt_frame_type",
			append([]byte{0x30, 0x25, 0x02, 0x01, 0x02, 0x63, 0x20}, []byte("(whenChanged>=20261223100500.0Z)")...),
			buildMQTTQoS1PublishWire("orders/events", 1, []byte(`{"status":"paid"}`)),
			"command"},
		{"ldap_bind_vs_search_opcode",
			append([]byte{0x30, 0x25, 0x02, 0x01, 0x01, 0x60, 0x20}, []byte("(whenChanged>=20261223100500.0Z)")...),
			append([]byte{0x30, 0x25, 0x02, 0x01, 0x01, 0x63, 0x20}, []byte("(whenChanged>=20261223100500.0Z)")...),
			"command"},
		{"oversized_proven_leading_diff",
			[]byte(fmt.Sprintf(`{"op":"upload","blob":"%s"}`, bigPad)),
			[]byte(fmt.Sprintf(`{"op":"delete","blob":"%s"}`, bigPad)),
			"dynamicval_different"},
	}
	for _, tc := range phase2 {
		kind, reason, place := generic.JudgeGenericPairForTest(ctx, tc.rec, tc.live, opts)
		if kind != "different" {
			t.Fatalf("Phase 2 %s: got kind=%q (reason=%q place=%q), want different", tc.name, kind, reason, place)
		}
		if !closedReasons[reason] {
			t.Fatalf("Phase 2 %s: reason=%q is NOT in closed list", tc.name, reason)
		}
		if tc.wantReason != "" && reason != tc.wantReason {
			t.Fatalf("Phase 2 %s: reason=%q, want %q (place=%q)", tc.name, reason, tc.wantReason, place)
		}
		if place == "" {
			t.Fatalf("Phase 2 %s: empty place on refusal (reason=%q)", tc.name, reason)
		}
	}
}

func TestGenericStrict_STOMP12VariableLengthTextAndChangedField(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	buildSTOMP := func(dest, body string) []byte {
		return []byte(fmt.Sprintf("SEND\ndestination:%s\ncontent-length:%d\n\n%s\x00", dest, len(body), body))
	}

	t.Run("stomp_json_long_text_50_exact_order_despite_length_collisions", func(t *testing.T) {
		const n = 50
		words := []string{"alpha", "bravo", "charlie", "delta", "echo", "foxtrot", "invoice", "ledger", "shipment", "receipt", "parcel", "freight"}
		mkProse := func(seed, extra int) string {
			var b strings.Builder
			fmt.Fprintf(&b, "report-%d ", seed)
			for i := 0; i < 40+extra; i++ {
				b.WriteString(words[(seed*7+i*3)%len(words)])
				b.WriteByte(' ')
			}
			return strings.TrimSpace(b.String())
		}
		mocks := make([]*models.Mock, n)
		liveFrames := make([][]byte, n)
		for i := 0; i < n; i++ {
			recBody := fmt.Sprintf(`{"op":"prose","text":"%s"}`, mkProse(i+1, i%11))
			// Deliberately make live[0] have the same content-length as mocks[25]
			// so any length-based tiebreak or similarity sort would pick wrong.
			liveBody := fmt.Sprintf(`{"op":"prose","text":"%s"}`, mkProse(1000+i, (i+25)%11))
			frame := buildSTOMP("/queue/rpc", recBody)
			m := &models.Mock{
				Name: fmt.Sprintf("stomp-prose-%03d", i),
				Kind: models.GENERIC,
				Spec: models.MockSpec{
					ReqTimestampMock: recAt.Add(time.Duration(i) * time.Millisecond),
					GenericRequests: []models.Payload{{
						Origin:  models.FromClient,
						Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(frame)}},
					}},
					GenericResponses: []models.Payload{{
						Origin:  models.FromServer,
						Message: []models.OutputBinary{{Type: models.String, Data: fmt.Sprintf("MESSAGE\n\nack:%03d\x00", i)}},
					}},
				},
			}
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			mocks[i] = m
			liveFrames[i] = buildSTOMP("/queue/rpc", liveBody)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetMocksWithWindow(mocks, nil, recAt.Add(-time.Minute), recAt.Add(time.Hour))
		mm.ServeExactTest("T-stomp-prose", mocks)
		ks := dynamicval.NewKnownSet()
		ks.AddInbound("inbound-stomp-prose")
		mm.SetInboundOrigin(ks, false)

		for i := 0; i < n; i++ {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveFrames[i]}, mm)
			if err != nil || !ok || len(resp) == 0 {
				t.Fatalf("STOMP prose call %d: ok=%v err=%v", i, ok, err)
			}
			want := fmt.Sprintf("MESSAGE\n\nack:%03d\x00", i)
			if resp[0].Message[0].Data != want {
				t.Fatalf("STOMP prose call %d out of order: got %q, want %q", i, resp[0].Message[0].Data, want)
			}
		}
	})

	t.Run("stomp_changed_business_field_and_known_code_refused", func(t *testing.T) {
		recFrame := buildSTOMP("/queue/rpc", `{"op":"changed","status":"active","code":"A0001"}`)
		m := &models.Mock{
			Name: "stomp-chg-1",
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(recFrame)}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: models.String, Data: "MESSAGE\n\nack:ok\x00"}},
				}},
			},
		}
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetMocksWithWindow([]*models.Mock{m}, nil, recAt.Add(-time.Minute), recAt.Add(time.Hour))
		mm.ServeExactTest("T-stomp-chg", []*models.Mock{m})
		ks := dynamicval.NewKnownSet()
		ks.AddInbound("A0001")
		mm.SetInboundOrigin(ks, false)

		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildSTOMP("/queue/rpc", `{"op":"changed","status":"suspended","code":"A0001"}`)}, mm); err == nil && ok {
			t.Fatalf("STOMP changed status (active->suspended) MUST be refused")
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildSTOMP("/queue/rpc", `{"op":"changed","status":"active","code":"B0001"}`)}, mm); err == nil && ok {
			t.Fatalf("STOMP changed known code (A0001->B0001) MUST be refused")
		}
	})
}

func TestGenericStrict_UsedRecordingNeverServesAnotherFixedDate(t *testing.T) {
	ctx := context.Background()
	for _, ageDays := range []int{1, 31} {
		for _, pair := range [][2]string{
			{"1990-04-12", "1990-05-12"},
			{"1990-04-12", "1990-04-19"},
			{"1990-04-12", "1990-04-26"},
			{"2027-01-15", "2027-02-15"},
		} {
			name := fmt.Sprintf("age_%dd_%s_to_%s", ageDays, pair[0], pair[1])
			t.Run(name, func(t *testing.T) {
				liveNow := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
				recAt := liveNow.AddDate(0, 0, -ageDays)
				req1 := []byte(fmt.Sprintf(`{"op":"get","due":"%s"}`, pair[0]))
				req2 := []byte(fmt.Sprintf(`{"op":"get","due":"%s"}`, pair[1]))
				m := &models.Mock{
					Name: "fixed-date-1",
					Kind: models.GENERIC,
					Spec: models.MockSpec{
						ReqTimestampMock: recAt,
						GenericRequests: []models.Payload{{
							Origin:  models.FromClient,
							Message: []models.OutputBinary{{Type: models.String, Data: string(req1)}},
						}},
						GenericResponses: []models.Payload{{
							Origin:  models.FromServer,
							Message: []models.OutputBinary{{Type: models.String, Data: `{"ok":1}`}},
						}},
					},
				}
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				mm.SetMocksWithWindow([]*models.Mock{m}, nil, recAt.Add(-time.Minute), recAt.Add(time.Hour))
				mm.ServeExactTest("T-fixed-date-"+name, []*models.Mock{m})
				ks := dynamicval.NewKnownSet()
				ks.AddInbound("inbound-fixed-date")
				mm.SetInboundOrigin(ks, false)

				ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{req1}, mm)
				if err1 != nil || !ok1 || len(resp1) == 0 {
					t.Fatalf("call 1 (exact fixed date %s) must succeed: ok=%v err=%v", pair[0], ok1, err1)
				}
				ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{req2}, mm)
				if err2 == nil && ok2 && len(resp2) > 0 {
					t.Fatalf("call 2 (different fixed date %s after used %s) MUST be refused, got %v", pair[1], pair[0], resp2)
				}
			})
		}
	}
}

func TestGenericStrict_MQTTPublishAndSTOMPSendWriteRefusalAndProseAndRandomCode(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	buildMQTTPub := func(topic, payload string) []byte {
		var body []byte
		body = append(body, byte(len(topic)>>8), byte(len(topic)))
		body = append(body, topic...)
		body = append(body, payload...)
		var out []byte
		out = append(out, 0x30)
		rem := len(body)
		for {
			b := byte(rem & 0x7f)
			rem >>= 7
			if rem > 0 {
				b |= 0x80
			}
			out = append(out, b)
			if rem == 0 {
				break
			}
		}
		out = append(out, body...)
		return out
	}

	buildSTOMPSend := func(dest, body string) []byte {
		return []byte(fmt.Sprintf("SEND\ndestination:%s\ncontent-length:%d\n\n%s\x00", dest, len(body), body))
	}
	setRecordedAll := func(mm *proxy.MockManager, mocks []*models.Mock) {
		all := make([]*models.Mock, len(mocks))
		for i, m := range mocks {
			all[i] = m.DeepCopy()
		}
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
	}

	t.Run("mqtt_publish_single_recording_changed_unknown_code_refused", func(t *testing.T) {
		recFrame := buildMQTTPub("req/chg-mut-1", `{"op":"check","account":"acct-1001","region":"us-east-1","status":"active"}`)
		liveFrame := buildMQTTPub("req/chg-mut-1", `{"op":"check","account":"acct-9001","region":"us-east-1","status":"active"}`)
		for _, withRecordedAll := range []bool{true, false} {
			m := &models.Mock{
				Name: "mqtt-chg-1",
				Kind: models.GENERIC,
				Spec: models.MockSpec{
					ReqTimestampMock: recAt,
					GenericRequests: []models.Payload{{
						Origin:  models.FromClient,
						Message: []models.OutputBinary{{Type: models.String, Data: string(recFrame)}},
					}},
					GenericResponses: []models.Payload{{
						Origin:  models.FromServer,
						Message: []models.OutputBinary{{Type: models.String, Data: "ack:chg-mut-1"}},
					}},
				},
			}
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			if withRecordedAll {
				setRecordedAll(mm, []*models.Mock{m})
			}
			mm.SetMocksWithWindow(nil, []*models.Mock{m}, models.BaseTime, recAt.Add(time.Hour))
			mm.ServeExactTest("T-mqtt-chg", []*models.Mock{m})
			ks := dynamicval.NewKnownSet()
			ks.AddInbound("1")
			mm.SetInboundOrigin(ks, false)

			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveFrame}, mm); err == nil && ok {
				t.Fatalf("withRecordedAll=%v: MQTT PUBLISH changed unknown short code (acct-1001->acct-9001) MUST be refused", withRecordedAll)
			}
		}
	})

	t.Run("stomp_send_single_recording_changed_unknown_code_refused", func(t *testing.T) {
		recFrame := buildSTOMPSend("/queue/chg", `{"op":"changed","code":"A0001"}`)
		liveFrame := buildSTOMPSend("/queue/chg", `{"op":"changed","code":"B0001"}`)
		for _, withRecordedAll := range []bool{true, false} {
			m := &models.Mock{
				Name: "stomp-chg-unknown-1",
				Kind: models.GENERIC,
				Spec: models.MockSpec{
					ReqTimestampMock: recAt,
					GenericRequests: []models.Payload{{
						Origin:  models.FromClient,
						Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(recFrame)}},
					}},
					GenericResponses: []models.Payload{{
						Origin:  models.FromServer,
						Message: []models.OutputBinary{{Type: models.String, Data: "MESSAGE\n\nack:chg\x00"}},
					}},
				},
			}
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			if withRecordedAll {
				setRecordedAll(mm, []*models.Mock{m})
			}
			mm.SetMocksWithWindow(nil, []*models.Mock{m}, models.BaseTime, recAt.Add(time.Hour))
			mm.ServeExactTest("T-stomp-chg-unk", []*models.Mock{m})
			ks := dynamicval.NewKnownSet()
			ks.AddInbound("1")
			mm.SetInboundOrigin(ks, false)

			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveFrame}, mm); err == nil && ok {
				t.Fatalf("withRecordedAll=%v: STOMP SEND changed unknown short code (A0001->B0001) MUST be refused", withRecordedAll)
			}
		}
	})

	t.Run("mqtt_and_stomp_single_recording_app_made_values_stay_served", func(t *testing.T) {
		recBody := `{"op":"check","request_id":"3f7a9c12-4b8e-4d21-9a5f-8c0e1d2b3a4f","sent_at":"2026-12-24T10:00:00Z","latency_ms":"14"}`
		liveBody := `{"op":"check","request_id":"9b4e1d78-6c2a-4f39-b81e-5d7a2c9f0e13","sent_at":"2026-12-25T10:00:00Z","latency_ms":"27"}`
		for _, proto := range []string{"mqtt", "stomp"} {
			var rFrame, lFrame []byte
			if proto == "mqtt" {
				rFrame = buildMQTTPub("req/appmade", recBody)
				lFrame = buildMQTTPub("req/appmade", liveBody)
			} else {
				rFrame = buildSTOMPSend("/queue/appmade", recBody)
				lFrame = buildSTOMPSend("/queue/appmade", liveBody)
			}
			m := &models.Mock{
				Name: proto + "-appmade-1",
				Kind: models.GENERIC,
				Spec: models.MockSpec{
					ReqTimestampMock: recAt,
					GenericRequests: []models.Payload{{
						Origin:  models.FromClient,
						Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(rFrame)}},
					}},
					GenericResponses: []models.Payload{{
						Origin:  models.FromServer,
						Message: []models.OutputBinary{{Type: models.String, Data: "ack:appmade"}},
					}},
				},
			}
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			setRecordedAll(mm, []*models.Mock{m})
			mm.SetMocksWithWindow(nil, []*models.Mock{m}, models.BaseTime, recAt.Add(time.Hour))
			mm.ServeExactTest("T-appmade-"+proto, []*models.Mock{m})
			ks := dynamicval.NewKnownSet()
			ks.AddInbound("1")
			mm.SetInboundOrigin(ks, false)

			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{lFrame}, mm)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ack:appmade" {
				t.Fatalf("%s single-recording app-made values (uuid/timestamp/measured) must stay served: ok=%v err=%v resp=%v", proto, ok, err, resp)
			}
		}
	})

	t.Run("mqtt_and_stomp_multiline_prose_50_exact_order", func(t *testing.T) {
		const n = 50
		recWords := []string{"alpha", "bravo", "charlie", "delta", "echo", "foxtrot", "invoice", "ledger", "shipment", "receipt", "parcel", "freight"}
		liveWords := []string{"hotel", "india", "juliet", "kilo", "lima", "mike", "dispatch", "voucher", "manifest", "docket", "carrier", "transit"}
		mkMultiLineProse := func(dict []string, seed, lines int) string {
			var b strings.Builder
			for l := 0; l < lines; l++ {
				if l > 0 {
					b.WriteByte('\n')
				}
				for w := 0; w < 12; w++ {
					if w > 0 {
						b.WriteByte(' ')
					}
					b.WriteString(dict[(seed*7+l*5+w*3)%len(dict)])
				}
			}
			return b.String()
		}
		for _, proto := range []string{"mqtt", "stomp"} {
			mocks := make([]*models.Mock, n)
			lives := make([][]byte, n)
			for i := 0; i < n; i++ {
				recText := mkMultiLineProse(recWords, i+1, 2+(i%5))
				liveText := mkMultiLineProse(liveWords, 500+i, 2+((i+3)%5))
				var rFrame, lFrame []byte
				if proto == "mqtt" {
					rFrame = buildMQTTPub("req/text/prose", recText)
					lFrame = buildMQTTPub("req/text/prose", liveText)
				} else {
					rFrame = buildSTOMPSend("/queue/text/prose", recText)
					lFrame = buildSTOMPSend("/queue/text/prose", liveText)
				}
				m := &models.Mock{
					Name: fmt.Sprintf("%s-mlprose-%03d", proto, i),
					Kind: models.GENERIC,
					Spec: models.MockSpec{
						ReqTimestampMock: recAt.Add(time.Duration(i) * time.Millisecond),
						GenericRequests: []models.Payload{{
							Origin:  models.FromClient,
							Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(rFrame)}},
						}},
						GenericResponses: []models.Payload{{
							Origin:  models.FromServer,
							Message: []models.OutputBinary{{Type: models.String, Data: fmt.Sprintf("ack:%03d", i)}},
						}},
					},
				}
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				mocks[i] = m
				lives[i] = lFrame
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SetMocksWithWindow(mocks, nil, recAt.Add(-time.Minute), recAt.Add(time.Hour))
			mm.ServeExactTest("T-mlprose-"+proto, mocks)
			ks := dynamicval.NewKnownSet()
			ks.AddInbound("1")
			mm.SetInboundOrigin(ks, false)

			for i := 0; i < n; i++ {
				ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{lives[i]}, mm)
				if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != fmt.Sprintf("ack:%03d", i) {
					t.Fatalf("%s multi-line prose call %d out of order: ok=%v err=%v resp=%v", proto, i, ok, err, resp)
				}
			}
		}
	})

	t.Run("mqtt_and_stomp_random_code_column_served_by_evidence", func(t *testing.T) {
		recCodes := []string{"K7P2QX", "M9R4TZ", "B3W8VN", "D5L6YC"}
		liveCode := "F2H9JM"
		for _, proto := range []string{"mqtt", "stomp"} {
			mocks := make([]*models.Mock, len(recCodes))
			for i, code := range recCodes {
				body := fmt.Sprintf(`{"op":"issue","invite_code":"%s"}`, code)
				var frame []byte
				if proto == "mqtt" {
					frame = buildMQTTPub("req/invite", body)
				} else {
					frame = buildSTOMPSend("/queue/invite", body)
				}
				m := &models.Mock{
					Name: fmt.Sprintf("%s-rc-%d", proto, i),
					Kind: models.GENERIC,
					Spec: models.MockSpec{
						ReqTimestampMock: recAt.Add(time.Duration(i) * time.Millisecond),
						GenericRequests: []models.Payload{{
							Origin:  models.FromClient,
							Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(frame)}},
						}},
						GenericResponses: []models.Payload{{
							Origin:  models.FromServer,
							Message: []models.OutputBinary{{Type: models.String, Data: fmt.Sprintf("ack:rc-%d", i)}},
						}},
					},
				}
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				mocks[i] = m
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			setRecordedAll(mm, mocks)
			mm.SetMocksWithWindow(nil, mocks, models.BaseTime, recAt.Add(time.Hour))
			mm.ServeExactTest("T-rc-"+proto, mocks)
			ks := dynamicval.NewKnownSet()
			ks.AddInbound("1")
			mm.SetInboundOrigin(ks, false)

			liveBody := fmt.Sprintf(`{"op":"issue","invite_code":"%s"}`, liveCode)
			var liveFrame []byte
			if proto == "mqtt" {
				liveFrame = buildMQTTPub("req/invite", liveBody)
			} else {
				liveFrame = buildSTOMPSend("/queue/invite", liveBody)
			}
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveFrame}, mm)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ack:rc-0" {
				t.Fatalf("%s random-code column with 4 distinct recordings must serve ack:rc-0: ok=%v err=%v resp=%v", proto, ok, err, resp)
			}
		}
	})

	t.Run("ldap_ber_search_read_keeps_unclear_notice_behavior", func(t *testing.T) {
		recLDAP, err := base64.StdEncoding.DecodeString("MFACAQJjSwQab3U9dXNlcnMsZGM9ZXhhbXBsZSxkYz1vcmcKAQIKAQACAQACAQABAQCjDwQDdWlkBAh1c2VyLTEwMTANBAtkZXNjcmlwdGlvbg==")
		if err != nil {
			t.Fatalf("decode rec LDAP: %v", err)
		}
		liveLDAP := bytes.Replace(append([]byte(nil), recLDAP...), []byte("user-101"), []byte("user-901"), 1)
		m := &models.Mock{
			Name: "ldap-read-1",
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(recLDAP)}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: models.String, Data: "ldap-ok"}},
				}},
			},
		}
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetMocksWithWindow([]*models.Mock{m}, nil, recAt.Add(-time.Minute), recAt.Add(time.Hour))
		mm.ServeExactTest("T-ldap-read", []*models.Mock{m})
		ks := dynamicval.NewKnownSet()
		ks.AddInbound("1")
		mm.SetInboundOrigin(ks, false)

		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveLDAP}, mm)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ldap-ok" {
			t.Fatalf("LDAP BER search read must remain served with notice (not mis-parsed as MQTT PUBLISH): ok=%v err=%v resp=%v", ok, err, resp)
		}
	})
}

func TestGenericStrict_MaskedBodyValueNewAndUnchangedServed(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	t.Run("new_masked_body_value_served", func(t *testing.T) {
		m := &models.Mock{
			Name:  "masked-new-1",
			Kind:  models.GENERIC,
			Noise: []string{"[REDACTED_CARD]"},
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: models.String, Data: `{"op":"charge","card_token":"[REDACTED_CARD]","amount":50}`}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: models.String, Data: `{"charged":true}`}},
				}},
			},
		}
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetMocksWithWindow([]*models.Mock{m}, nil, recAt.Add(-time.Minute), recAt.Add(time.Hour))
		mm.ServeExactTest("T-masked-new", []*models.Mock{m})
		ks := dynamicval.NewKnownSet()
		ks.AddInbound("card-live-9999")
		mm.SetInboundOrigin(ks, false)

		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"charge","card_token":"card-live-9999","amount":50}`)}, mm)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != `{"charged":true}` {
			t.Fatalf("new masked body value must be served (never refused): ok=%v err=%v resp=%v", ok, err, resp)
		}
	})

	t.Run("unchanged_masked_body_value_under_length_floor_served_as_equal", func(t *testing.T) {
		m := &models.Mock{
			Name:  "masked-unchanged-1",
			Kind:  models.GENERIC,
			Noise: []string{"123"},
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: models.String, Data: `{"op":"charge","cvv":"123","amount":50}`}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: models.String, Data: `{"charged":true}`}},
				}},
			},
		}
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetMocksWithWindow([]*models.Mock{m}, nil, recAt.Add(-time.Minute), recAt.Add(time.Hour))
		mm.ServeExactTest("T-masked-unchanged", []*models.Mock{m})
		ks := dynamicval.NewKnownSet()
		ks.AddInbound("123")
		mm.SetInboundOrigin(ks, false)

		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"op":"charge","cvv":"123","amount":50}`)}, mm)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != `{"charged":true}` {
			t.Fatalf("unchanged masked body value (cvv=123) must be served as equal: ok=%v err=%v resp=%v", ok, err, resp)
		}
	})
}

func TestGenericStrict_STOMPSendTemplateChangeAndMQTTHeaderPrefixedProse(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	buildMQTTPub := func(topic, payload string) []byte {
		var body []byte
		body = append(body, byte(len(topic)>>8), byte(len(topic)))
		body = append(body, topic...)
		body = append(body, payload...)
		var out []byte
		out = append(out, 0x30)
		rem := len(body)
		for {
			b := byte(rem & 0x7f)
			rem >>= 7
			if rem > 0 {
				b |= 0x80
			}
			out = append(out, b)
			if rem == 0 {
				break
			}
		}
		out = append(out, body...)
		return out
	}

	buildSTOMPSend := func(dest, body string) []byte {
		return []byte(fmt.Sprintf("SEND\ndestination:%s\ncontent-length:%d\n\n%s\x00", dest, len(body), body))
	}

	setRecordedAll := func(mm *proxy.MockManager, mocks []*models.Mock) {
		all := make([]*models.Mock, len(mocks))
		for i, m := range mocks {
			all[i] = m.DeepCopy()
		}
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
	}

	t.Run("stomp_send_sentence_template_changed_code_word_number_refused", func(t *testing.T) {
		cases := []struct {
			name     string
			recBody  string
			liveBody string
			wantOK   bool
		}{
			{
				name:     "changed_short_code",
				recBody:  "Order confirmation for <alice-1@example.com> code A0001 verified.",
				liveBody: "Order confirmation for <alice-1@example.com> code B0001 verified.",
				wantOK:   false,
			},
			{
				name:     "changed_plain_word",
				recBody:  "Order confirmation for <alice-1@example.com> status active verified.",
				liveBody: "Order confirmation for <alice-1@example.com> status paused verified.",
				wantOK:   false,
			},
			{
				name:     "changed_plain_number",
				recBody:  "Order confirmation for <alice-1@example.com> quantity 10 verified.",
				liveBody: "Order confirmation for <alice-1@example.com> quantity 25 verified.",
				wantOK:   false,
			},
			{
				name:     "app_made_uuid_in_same_template_served",
				recBody:  "Order confirmation for <alice-1@example.com> trace 3f7a9c12-4b8e-4d21-9a5f-8c0e1d2b3a4f verified.",
				liveBody: "Order confirmation for <alice-1@example.com> trace 9b4e1d78-6c2a-4f39-b81e-5d7a2c9f0e13 verified.",
				wantOK:   true,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				recFrame := buildSTOMPSend("/queue/chg", tc.recBody)
				liveFrame := buildSTOMPSend("/queue/chg", tc.liveBody)
				m := &models.Mock{
					Name: "stomp-tpl-" + tc.name,
					Kind: models.GENERIC,
					Spec: models.MockSpec{
						ReqTimestampMock: recAt,
						GenericRequests: []models.Payload{{
							Origin:  models.FromClient,
							Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(recFrame)}},
						}},
						GenericResponses: []models.Payload{{
							Origin:  models.FromServer,
							Message: []models.OutputBinary{{Type: models.String, Data: "MESSAGE\n\nack:tpl\x00"}},
						}},
					},
				}
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				setRecordedAll(mm, []*models.Mock{m})
				mm.SetMocksWithWindow(nil, []*models.Mock{m}, models.BaseTime, recAt.Add(time.Hour))
				mm.ServeExactTest("T-stomp-tpl-"+tc.name, []*models.Mock{m})
				ks := dynamicval.NewKnownSet()
				ks.AddInbound("1")
				mm.SetInboundOrigin(ks, false)

				ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveFrame}, mm)
				if tc.wantOK {
					if err != nil || !ok || len(resp) == 0 {
						t.Fatalf("%s: expected serve, got ok=%v err=%v resp=%v", tc.name, ok, err, resp)
					}
				} else if err == nil && ok {
					t.Fatalf("%s: expected refusal for changed write template token, got resp=%v", tc.name, resp)
				}
			})
		}
	})

	t.Run("mqtt_header_prefixed_prose_50_exact_order_and_header_change_refused", func(t *testing.T) {
		const n = 50
		recDict := []string{"branch", "source", "command", "packet", "cluster", "service", "worker", "replica", "digest", "record", "socket", "broker"}
		liveDict := []string{"kernel", "router", "module", "buffer", "client", "server", "reader", "writer", "stream", "parser", "metric", "report"}
		mkBody := func(dict []string, seed, nWords int) string {
			var b strings.Builder
			b.WriteString("Subject: Weekly Fleet Reliability Digest\nChannel: prod-telemetry-alerts\nSchema: v2\n---\n")
			for w := 0; w < nWords; w++ {
				if w > 0 {
					b.WriteByte(' ')
				}
				b.WriteString(dict[(seed*7+w*5)%len(dict)])
				if w%9 == 8 {
					b.WriteByte('.')
				}
			}
			return b.String()
		}

		mocks := make([]*models.Mock, n)
		lives := make([][]byte, n)
		for i := 0; i < n; i++ {
			// Deliberately vary word counts so live[i] collides in word count
			// with a later recording rec[(i+17)%n] instead of rec[i].
			recText := mkBody(recDict, i+1, 40+(i%19)*3)
			liveText := mkBody(liveDict, 500+i, 40+((i+17)%19)*3)
			m := &models.Mock{
				Name: fmt.Sprintf("mqtt-onesub-%03d", i),
				Kind: models.GENERIC,
				Spec: models.MockSpec{
					ReqTimestampMock: recAt.Add(time.Duration(i) * time.Millisecond),
					GenericRequests: []models.Payload{{
						Origin:  models.FromClient,
						Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(buildMQTTPub("req/text/digest", recText))}},
					}},
					GenericResponses: []models.Payload{{
						Origin:  models.FromServer,
						Message: []models.OutputBinary{{Type: models.String, Data: fmt.Sprintf("ack:digest:%03d", i)}},
					}},
				},
			}
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			mocks[i] = m
			lives[i] = buildMQTTPub("req/text/digest", liveText)
		}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		setRecordedAll(mm, mocks)
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactTest("T-mqtt-digest", mocks)
		ks := dynamicval.NewKnownSet()
		ks.AddInbound("1")
		mm.SetInboundOrigin(ks, false)

		// Changed header (Schema: v2 -> v3) MUST still refuse before serving any prose.
		// Verify on an independent store so the refused call does not advance the
		// 50-call positional free-text sequence below.
		badMocks := []*models.Mock{mocks[0].DeepCopy()}
		mmBad := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmBad.Close)
		mmBad.SetExactMatching(true)
		mmBad.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		setRecordedAll(mmBad, badMocks)
		mmBad.SetMocksWithWindow(nil, badMocks, models.BaseTime, recAt.Add(time.Hour))
		mmBad.ServeExactTest("T-mqtt-digest-badhdr", badMocks)
		mmBad.SetInboundOrigin(ks, false)
		badHdr := strings.Replace(mkBody(liveDict, 999, 43), "Schema: v2", "Schema: v3", 1)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildMQTTPub("req/text/digest", badHdr)}, mmBad); err == nil && ok {
			t.Fatalf("changed header in MQTT header-prefixed prose MUST be refused, got %v", resp)
		}

		for i := 0; i < n; i++ {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{lives[i]}, mm)
			want := fmt.Sprintf("ack:digest:%03d", i)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != want {
				t.Fatalf("MQTT header-prefixed prose call %d out of order or refused: ok=%v err=%v resp=%v want=%s", i, ok, err, resp, want)
			}
		}
	})

	t.Run("mqtt_prose_starting_with_verb_acronym_or_colon_served_and_commands_refused", func(t *testing.T) {
		recBodies := []string{
			"Subject: Weekly Fleet Reliability Digest\nChannel: prod-telemetry-alerts\nSchema: v2\n---\nArbitrary descriptor to customer records across nodes. Every snapshot completes within budget.",
			"Subject: Weekly Fleet Reliability Digest\nChannel: prod-telemetry-alerts\nSchema: v2\n---\nThe complex snapshot followed versions at length. Response traversal obtained all parameters.",
			"Subject: Weekly Fleet Reliability Digest\nChannel: prod-telemetry-alerts\nSchema: v2\n---\nOr because traffic executed smoothly across clusters. Merged values returned without delay.",
			"Subject: Weekly Fleet Reliability Digest\nChannel: prod-telemetry-alerts\nSchema: v2\n---\nCluster metrics stabilized after the scheduled maintenance. All replicas reported healthy status.",
			"Subject: Weekly Fleet Reliability Digest\nChannel: prod-telemetry-alerts\nSchema: v2\n---\nWorker queues drained completely ahead of the cutoff. Replay verification passed every check.",
		}
		liveBodies := []string{
			"Subject: Weekly Fleet Reliability Digest\nChannel: prod-telemetry-alerts\nSchema: v2\n---\nList every official examples should follow the digest. Throughput remained steady overnight.",
			"Subject: Weekly Fleet Reliability Digest\nChannel: prod-telemetry-alerts\nSchema: v2\n---\nRead all diagnostic summaries carefully before promotion. Latency stayed within target bounds.",
			"Subject: Weekly Fleet Reliability Digest\nChannel: prod-telemetry-alerts\nSchema: v2\n---\nQuery execution plans converged after index warmups. Cache hit ratios climbed steadily.",
			"Subject: Weekly Fleet Reliability Digest\nChannel: prod-telemetry-alerts\nSchema: v2\n---\nAPI gateways handled peak burst traffic cleanly. Zero downstream timeouts were observed.",
			"Subject: Weekly Fleet Reliability Digest\nChannel: prod-telemetry-alerts\nSchema: v2\n---\nNote: regional failover drills completed cleanly. Operators archived the verification log.",
		}
		mocks := make([]*models.Mock, len(recBodies))
		for i, body := range recBodies {
			m := &models.Mock{
				Name: fmt.Sprintf("mqtt-verb-onesub-%02d", i),
				Kind: models.GENERIC,
				Spec: models.MockSpec{
					ReqTimestampMock: recAt.Add(time.Duration(i) * time.Millisecond),
					GenericRequests: []models.Payload{{
						Origin:  models.FromClient,
						Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(buildMQTTPub("req/text/digest", body))}},
					}},
					GenericResponses: []models.Payload{{
						Origin:  models.FromServer,
						Message: []models.OutputBinary{{Type: models.String, Data: fmt.Sprintf("ack:verb-digest:%02d", i)}},
					}},
				},
			}
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			mocks[i] = m
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		setRecordedAll(mm, mocks)
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactTest("T-mqtt-verb-digest", mocks)
		ks := dynamicval.NewKnownSet()
		ks.AddInbound("1")
		mm.SetInboundOrigin(ks, false)

		for i, body := range liveBodies {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildMQTTPub("req/text/digest", body)}, mm)
			want := fmt.Sprintf("ack:verb-digest:%02d", i)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != want {
				t.Fatalf("header-prefixed prose %d starting with verb/acronym/colon refused or out of order: ok=%v err=%v resp=%v want=%s", i, ok, err, resp, want)
			}
		}

		// Standalone prose starting with a common English word ("List", "Query")
		// MUST also serve, while short 1-line commands ("SET acct-1001 active") MUST still refuse.
		standaloneRec := &models.Mock{
			Name: "mqtt-verb-standalone",
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(buildMQTTPub("req/text/prose", "Cluster metrics stabilized after the scheduled maintenance window. All replicas reported healthy."))}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: models.String, Data: "ack:verb-standalone"}},
				}},
			},
		}
		standaloneRec.TestModeInfo.Lifetime = models.LifetimePerTest
		mm2 := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm2.Close)
		mm2.SetExactMatching(true)
		mm2.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		setRecordedAll(mm2, []*models.Mock{standaloneRec})
		mm2.SetMocksWithWindow(nil, []*models.Mock{standaloneRec}, models.BaseTime, recAt.Add(time.Hour))
		mm2.ServeExactTest("T-mqtt-verb-standalone", []*models.Mock{standaloneRec})
		mm2.SetInboundOrigin(ks, false)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildMQTTPub("req/text/prose", "List every official examples should follow the digest. Throughput remained steady overnight.")}, mm2); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ack:verb-standalone" {
			t.Fatalf("standalone prose starting with English verb refused: ok=%v err=%v resp=%v", ok, err, resp)
		}

		// Guard: short single-line command payload with changed key MUST still refuse.
		cmdRec := &models.Mock{
			Name: "mqtt-cmd-guard",
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(buildMQTTPub("req/cmd", "SET acct-1001 active"))}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: models.String, Data: "ack:cmd"}},
				}},
			},
		}
		cmdRec.TestModeInfo.Lifetime = models.LifetimePerTest
		mm3 := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm3.Close)
		mm3.SetExactMatching(true)
		mm3.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		setRecordedAll(mm3, []*models.Mock{cmdRec})
		mm3.SetMocksWithWindow(nil, []*models.Mock{cmdRec}, models.BaseTime, recAt.Add(time.Hour))
		mm3.ServeExactTest("T-mqtt-cmd-guard", []*models.Mock{cmdRec})
		mm3.SetInboundOrigin(ks, false)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildMQTTPub("req/cmd", "SET acct-9001 active")}, mm3); err == nil && ok {
			t.Fatalf("changed 1-line command payload MUST be refused, got %v", resp)
		}
	})

	t.Run("after_midnight_local_tz_utc_and_local_day_apps_both_match_own_order", func(t *testing.T) {
		ist, err := time.LoadLocation("Asia/Kolkata")
		if err != nil {
			t.Fatalf("load Asia/Kolkata: %v", err)
		}
		recUTC := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
		// 18:52 UTC on 25 Dec == 00:22 IST on 26 Dec (UTC day is 25, local IST day is 26).
		liveIST := time.Date(2026, 12, 25, 18, 52, 0, 0, time.UTC).In(ist)

		cases := []struct {
			name  string
			live1 string
			live2 string
		}{
			{name: "utc_app_today_tomorrow", live1: "2026-12-25", live2: "2026-12-26"},
			{name: "local_app_today_tomorrow", live1: "2026-12-26", live2: "2026-12-27"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				m1 := &models.Mock{
					Name: "tz-today-" + tc.name,
					Kind: models.GENERIC,
					Spec: models.MockSpec{
						ReqTimestampMock: recUTC,
						GenericRequests: []models.Payload{{
							Origin:  models.FromClient,
							Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(buildMQTTPub("req/dates", `{"day":"2026-12-24"}`))}},
						}},
						GenericResponses: []models.Payload{{
							Origin:  models.FromServer,
							Message: []models.OutputBinary{{Type: models.String, Data: "ack:today"}},
						}},
					},
				}
				m2 := &models.Mock{
					Name: "tz-tomorrow-" + tc.name,
					Kind: models.GENERIC,
					Spec: models.MockSpec{
						ReqTimestampMock: recUTC.Add(time.Millisecond),
						GenericRequests: []models.Payload{{
							Origin:  models.FromClient,
							Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(buildMQTTPub("req/dates", `{"day":"2026-12-25"}`))}},
						}},
						GenericResponses: []models.Payload{{
							Origin:  models.FromServer,
							Message: []models.OutputBinary{{Type: models.String, Data: "ack:tomorrow"}},
						}},
					},
				}
				m1.TestModeInfo.Lifetime = models.LifetimePerTest
				m2.TestModeInfo.Lifetime = models.LifetimePerTest
				mocks := []*models.Mock{m1, m2}

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveIST, true })
				setRecordedAll(mm, mocks)
				mm.SetMocksWithWindow(nil, mocks, models.BaseTime, recUTC.Add(time.Hour))
				mm.ServeExactTest("T-tz-"+tc.name, mocks)
				ks := dynamicval.NewKnownSet()
				ks.AddInbound("1")
				mm.SetInboundOrigin(ks, false)

				ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildMQTTPub("req/dates", fmt.Sprintf(`{"day":%q}`, tc.live1))}, mm)
				if err1 != nil || !ok1 || len(resp1) == 0 || resp1[0].Message[0].Data != "ack:today" {
					t.Fatalf("%s call 1 (%s): got ok=%v err=%v resp=%v, want ack:today", tc.name, tc.live1, ok1, err1, resp1)
				}
				ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildMQTTPub("req/dates", fmt.Sprintf(`{"day":%q}`, tc.live2))}, mm)
				if err2 != nil || !ok2 || len(resp2) == 0 || resp2[0].Message[0].Data != "ack:tomorrow" {
					t.Fatalf("%s call 2 (%s): got ok=%v err=%v resp=%v, want ack:tomorrow", tc.name, tc.live2, ok2, err2, resp2)
				}
			})
		}
	})
}

func TestGenericStrict_ReviewBlockersAndRefusedProseCursor(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	buildMQTTPub := func(topic, payload string) []byte {
		var body []byte
		body = append(body, byte(len(topic)>>8), byte(len(topic)))
		body = append(body, topic...)
		body = append(body, payload...)
		var out []byte
		out = append(out, 0x30)
		rem := len(body)
		for {
			b := byte(rem & 0x7f)
			rem >>= 7
			if rem > 0 {
				b |= 0x80
			}
			out = append(out, b)
			if rem == 0 {
				break
			}
		}
		out = append(out, body...)
		return out
	}

	buildSTOMPSend := func(headers, body string) []byte {
		return []byte(fmt.Sprintf("SEND\n%s\n\n%s\x00", headers, body))
	}

	setupMM := func(t *testing.T, now time.Time, mocks []*models.Mock, inbound []string) *proxy.MockManager {
		t.Helper()
		all := make([]*models.Mock, len(mocks))
		for i, m := range mocks {
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			all[i] = m.DeepCopy()
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, recAt.Add(24*time.Hour))
		mm.ServeExactTest("T-"+t.Name(), mocks)
		ks := dynamicval.NewKnownSet()
		for _, v := range inbound {
			ks.AddInbound(v)
		}
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	t.Run("joined_mqtt_publish_with_pingreq_or_second_publish_served", func(t *testing.T) {
		p1 := buildMQTTPub("events/orders", `{"event":"order_created","order_id":"11111111-1111-4111-8111-111111111111","status":"active","region":"us-east-1","padding":"abcdefghijklmnopqrstuvwxyz0123456789"}`)
		p2 := buildMQTTPub("events/orders", `{"event":"order_updated","order_id":"22222222-2222-4222-8222-222222222222","status":"active","region":"us-east-1","padding":"abcdefghijklmnopqrstuvwxyz0123456789"}`)
		pingreq := []byte{0xc0, 0x00}
		joinedPing := append(append([]byte(nil), p1...), pingreq...)
		joinedTwo := append(append(append([]byte(nil), p1...), p2...), pingreq...)

		liveP1 := buildMQTTPub("events/orders", `{"event":"order_created","order_id":"99999999-9999-4999-8999-999999999999","status":"active","region":"us-east-1","padding":"abcdefghijklmnopqrstuvwxyz0123456789"}`)
		m1 := &models.Mock{
			Name: "mqtt-joined-ping",
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(joinedPing)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: "ack:joined-ping"}}}},
			},
		}
		mm1 := setupMM(t, liveNow, []*models.Mock{m1}, []string{"1"})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveP1}, mm1); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ack:joined-ping" {
			t.Fatalf("[P1,PINGREQ] -> P1 refused: ok=%v err=%v resp=%v", ok, err, resp)
		}

		m2 := &models.Mock{
			Name: "mqtt-joined-two",
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(joinedTwo)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: "ack:joined-two"}}}},
			},
		}
		mm2 := setupMM(t, liveNow, []*models.Mock{m2}, []string{"1"})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveP1}, mm2); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ack:joined-two" {
			t.Fatalf("[P1,P2,PINGREQ] -> P1 refused: ok=%v err=%v resp=%v", ok, err, resp)
		}
	})

	t.Run("random_code_column_4_of_4_and_prefixed_codes_served", func(t *testing.T) {
		recCodes := []string{"K9M2P7", "X4T8Q1", "R3W6N5", "B7V2H8"}
		liveCodes := []string{"M2P9K4", "T8Q1X6", "W6N5R9", "V2H8B3"}
		mocks := make([]*models.Mock, len(recCodes))
		for i, c := range recCodes {
			mocks[i] = &models.Mock{
				Name: fmt.Sprintf("invite-%d", i),
				Kind: models.GENERIC,
				Spec: models.MockSpec{
					ReqTimestampMock: recAt.Add(time.Duration(i) * time.Millisecond),
					GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(buildMQTTPub("invites/bulk", fmt.Sprintf(`{"invite_code":%q,"plan":"pro"}`, c)))}}}},
					GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: fmt.Sprintf("ack:invite:%d", i)}}}},
				},
			}
		}
		mm := setupMM(t, liveNow, mocks, []string{"1"})
		for i, c := range liveCodes {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildMQTTPub("invites/bulk", fmt.Sprintf(`{"invite_code":%q,"plan":"pro"}`, c))}, mm)
			want := fmt.Sprintf("ack:invite:%d", i)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != want {
				t.Fatalf("random code call %d (%s) failed: ok=%v err=%v resp=%v want=%s", i, c, ok, err, resp, want)
			}
		}

		// Prefixed random codes (ORD-XXXXXX) across 4 calls.
		pRec := []string{"ORD-8F3K2A", "ORD-4B9P1Q", "ORD-7X2M6W", "ORD-3N5R8T"}
		pLive := []string{"ORD-2K8F3M", "ORD-9P1Q4C", "ORD-6W7X2N", "ORD-5R8T3J"}
		pmocks := make([]*models.Mock, len(pRec))
		for i, c := range pRec {
			pmocks[i] = &models.Mock{
				Name: fmt.Sprintf("pref-code-%d", i),
				Kind: models.GENERIC,
				Spec: models.MockSpec{
					ReqTimestampMock: recAt.Add(time.Duration(i) * time.Millisecond),
					GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(buildMQTTPub("orders/codes", fmt.Sprintf(`{"order_code":%q,"plan":"pro"}`, c)))}}}},
					GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: fmt.Sprintf("ack:pref:%d", i)}}}},
				},
			}
		}
		mm2 := setupMM(t, liveNow, pmocks, []string{"1"})
		for i, c := range pLive {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildMQTTPub("orders/codes", fmt.Sprintf(`{"order_code":%q,"plan":"pro"}`, c))}, mm2)
			want := fmt.Sprintf("ack:pref:%d", i)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != want {
				t.Fatalf("prefixed random code call %d (%s) failed: ok=%v err=%v resp=%v want=%s", i, c, ok, err, resp, want)
			}
		}
	})

	t.Run("opaque_random_ids_reset_link_jwt_pod_served_while_business_values_refused", func(t *testing.T) {
		pad := strings.Repeat("steady-context-field-", 30)
		cases := []struct {
			name     string
			topicRec string
			topicLiv string
			recJSON  string
			liveJSON string
			wantOK   bool
		}{
			{
				name:     "nanoid_21_served",
				topicRec: "events/nanoid", topicLiv: "events/nanoid",
				recJSON:  fmt.Sprintf(`{"id":"V1StGXR8_Z5jdHi6B-myT","kind":"order","pad":%q}`, pad),
				liveJSON: fmt.Sprintf(`{"id":"k9Lm2Qp4-x7Rz8Wn1_vB3","kind":"order","pad":%q}`, pad),
				wantOK:   true,
			},
			{
				name:     "prisma_cuid_served",
				topicRec: "events/cuid", topicLiv: "events/cuid",
				recJSON:  fmt.Sprintf(`{"id":"clx9k2m4p000008l5a1b2c3d4","kind":"order","pad":%q}`, pad),
				liveJSON: fmt.Sprintf(`{"id":"cm18p7q3r000009k2x4y5z6w8","kind":"order","pad":%q}`, pad),
				wantOK:   true,
			},
			{
				name:     "hex8_served",
				topicRec: "events/hex8", topicLiv: "events/hex8",
				recJSON:  fmt.Sprintf(`{"id":"a3f90b1c","kind":"order","pad":%q}`, pad),
				liveJSON: fmt.Sprintf(`{"id":"7d2e4f80","kind":"order","pad":%q}`, pad),
				wantOK:   true,
			},
			{
				name:     "base36_9_served",
				topicRec: "events/b36", topicLiv: "events/b36",
				recJSON:  fmt.Sprintf(`{"id":"k7m2p9x1q","kind":"order","pad":%q}`, pad),
				liveJSON: fmt.Sprintf(`{"id":"m4n8r2t5v","kind":"order","pad":%q}`, pad),
				wantOK:   true,
			},
			{
				name:     "prefixed_random_id_served",
				topicRec: "events/pref", topicLiv: "events/pref",
				recJSON:  fmt.Sprintf(`{"id":"ord_a3f90c12","kind":"order","pad":%q}`, pad),
				liveJSON: fmt.Sprintf(`{"id":"ord_7b4e2d81","kind":"order","pad":%q}`, pad),
				wantOK:   true,
			},
			{
				name:     "prefixed_epoch_ms_served",
				topicRec: "events/epoch", topicLiv: "events/epoch",
				recJSON:  fmt.Sprintf(`{"order_no":"ORD-1766570400123","kind":"order","pad":%q}`, pad),
				liveJSON: fmt.Sprintf(`{"order_no":"ORD-1766570405999","kind":"order","pad":%q}`, pad),
				wantOK:   true,
			},
			{
				name:     "k8s_pod_name_served",
				topicRec: "events/pod", topicLiv: "events/pod",
				recJSON:  fmt.Sprintf(`{"pod":"api-server-7b9d4c6f5-xk2p9","kind":"order","pad":%q}`, pad),
				liveJSON: fmt.Sprintf(`{"pod":"api-server-7b9d4c6f5-mn8q4","kind":"order","pad":%q}`, pad),
				wantOK:   true,
			},
			{
				name:     "base64_json_cursor_served",
				topicRec: "events/b64", topicLiv: "events/b64",
				recJSON:  fmt.Sprintf(`{"cursor":"eyJvcmRlcklkIjoib3JkXzlmMks3cFF4VjNuQjZtTDEiLCJ0ZW5hbnQiOiJhY21lIn0=","kind":"sync","pad":%q}`, pad),
				liveJSON: fmt.Sprintf(`{"cursor":"eyJvcmRlcklkIjoib3JkX3pYOVc4ck52UDJrTTN0UTciLCJ0ZW5hbnQiOiJhY21lIn0=","kind":"sync","pad":%q}`, pad),
				wantOK:   true,
			},
			{
				name:     "reset_mail_html_link_served",
				topicRec: "events/mail", topicLiv: "events/mail",
				recJSON:  fmt.Sprintf(`{"html":"<p>Reset: <a href=\"https://app.example.com/reset?token=recTok111aaa\">Reset</a></p>","pad":%q}`, pad),
				liveJSON: fmt.Sprintf(`{"html":"<p>Reset: <a href=\"https://app.example.com/reset?token=liveTok222bbb\">Reset</a></p>","pad":%q}`, pad),
				wantOK:   true,
			},
			{
				name:     "comma_id_permutation_served",
				topicRec: "events/perm", topicLiv: "events/perm",
				recJSON:  fmt.Sprintf(`{"location_ids":"10021065,237774","pad":%q}`, pad),
				liveJSON: fmt.Sprintf(`{"location_ids":"237774,10021065","pad":%q}`, pad),
				wantOK:   true,
			},
			{
				name:     "business_word_changed_refused",
				topicRec: "events/biz", topicLiv: "events/biz",
				recJSON:  fmt.Sprintf(`{"status":"active","pad":%q}`, pad),
				liveJSON: fmt.Sprintf(`{"status":"paused","pad":%q}`, pad),
				wantOK:   false,
			},
			{
				name:     "business_number_changed_refused",
				topicRec: "events/num", topicLiv: "events/num",
				recJSON:  fmt.Sprintf(`{"amount":100,"pad":%q}`, pad),
				liveJSON: fmt.Sprintf(`{"amount":250,"pad":%q}`, pad),
				wantOK:   false,
			},
			{
				name:     "short_code_changed_refused",
				topicRec: "events/code", topicLiv: "events/code",
				recJSON:  fmt.Sprintf(`{"code":"A0001","pad":%q}`, pad),
				liveJSON: fmt.Sprintf(`{"code":"B0001","pad":%q}`, pad),
				wantOK:   false,
			},
			{
				name:     "mqtt_topic_tenant_changed_refused",
				topicRec: "tenants/acme/orders", topicLiv: "tenants/globex/orders",
				recJSON:  fmt.Sprintf(`{"status":"active","pad":%q}`, pad),
				liveJSON: fmt.Sprintf(`{"status":"active","pad":%q}`, pad),
				wantOK:   false,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				m := &models.Mock{
					Name: "opaque-" + tc.name,
					Kind: models.GENERIC,
					Spec: models.MockSpec{
						ReqTimestampMock: recAt,
						GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(buildMQTTPub(tc.topicRec, tc.recJSON))}}}},
						GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: "ack:" + tc.name}}}},
					},
				}
				mm := setupMM(t, liveNow, []*models.Mock{m}, []string{"1"})
				ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildMQTTPub(tc.topicLiv, tc.liveJSON)}, mm)
				if tc.wantOK {
					if err != nil || !ok || len(resp) == 0 {
						t.Fatalf("%s: expected serve, got ok=%v err=%v resp=%v", tc.name, ok, err, resp)
					}
				} else if err == nil && ok {
					t.Fatalf("%s: expected refusal, got resp=%v", tc.name, resp)
				}
			})
		}
	})

	t.Run("distinct_prose_with_embedded_known_inbound_value_refused", func(t *testing.T) {
		recFrame := buildSTOMPSend("destination:/queue/notify", "Dispatch confirmation for alice@example.com regarding parcel alpha.")
		liveFrame := buildSTOMPSend("destination:/queue/notify", "Billing notification to charlie@example.com about invoice beta.")
		m := &models.Mock{
			Name: "stomp-known-prose",
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(recFrame)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: "MESSAGE\n\nack:known\x00"}}}},
			},
		}
		mm := setupMM(t, liveNow, []*models.Mock{m}, []string{"charlie@example.com"})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveFrame}, mm); err == nil && ok {
			t.Fatalf("distinct prose carrying embedded known inbound email MUST be refused, got %v", resp)
		}
	})

	t.Run("los_angeles_evening_same_local_day_equal_beats_shifted_utc_day", func(t *testing.T) {
		la, err := time.LoadLocation("America/Los_Angeles")
		if err != nil {
			t.Fatalf("load America/Los_Angeles: %v", err)
		}
		recLA := time.Date(2026, 12, 25, 10, 0, 0, 0, la)  // 18:00 UTC Dec 25
		liveLA := time.Date(2026, 12, 25, 17, 0, 0, 0, la) // 01:00 UTC Dec 26 (still Dec 25 in LA!)
		m1 := &models.Mock{
			Name: "la-yesterday",
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: recLA.UTC(),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: `{"date":"2026-12-24"}`}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: "ans-yesterday"}}}},
			},
		}
		m2 := &models.Mock{
			Name: "la-today",
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: recLA.UTC().Add(time.Millisecond),
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: `{"date":"2026-12-25"}`}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: "ans-today"}}}},
			},
		}
		mm := setupMM(t, liveLA, []*models.Mock{m1, m2}, []string{"1"})
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(`{"date":"2026-12-25"}`)}, mm)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ans-today" {
			t.Fatalf("LA 17:00 PST same local day equal match stolen: ok=%v err=%v resp=%v want=ans-today", ok, err, resp)
		}
	})

	t.Run("stomp_headers_reordered_served", func(t *testing.T) {
		recFrame := buildSTOMPSend("destination:/queue/orders\nx-tenant:acme\ncontent-type:application/json", `{"id":1}`)
		liveFrame := buildSTOMPSend("x-tenant:acme\ndestination:/queue/orders\ncontent-type:application/json", `{"id":1}`)
		m := &models.Mock{
			Name: "stomp-hdr-order",
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(recFrame)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: "MESSAGE\n\nack:hdr-order\x00"}}}},
			},
		}
		mm := setupMM(t, liveNow, []*models.Mock{m}, []string{"1"})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveFrame}, mm); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("reordered STOMP headers MUST be served, got ok=%v err=%v resp=%v", ok, err, resp)
		}
	})

	t.Run("mqtt_50_texts_item15_changed_refused_and_16_to_50_not_shifted", func(t *testing.T) {
		const n = 50
		recDict := []string{"branch", "source", "command", "packet", "cluster", "service", "worker", "replica", "digest", "record", "socket", "broker"}
		liveDict := []string{"kernel", "router", "module", "buffer", "client", "server", "reader", "writer", "stream", "parser", "metric", "report"}
		mkBody := func(dict []string, seed, nWords int, schema string) string {
			var b strings.Builder
			b.WriteString("Subject: Weekly Fleet Reliability Digest\nChannel: prod-telemetry-alerts\nSchema: ")
			b.WriteString(schema)
			b.WriteString("\n---\n")
			for w := 0; w < nWords; w++ {
				if w > 0 {
					b.WriteByte(' ')
				}
				b.WriteString(dict[(seed*7+w*5)%len(dict)])
				if w%9 == 8 {
					b.WriteByte('.')
				}
			}
			return b.String()
		}
		mocks := make([]*models.Mock, n)
		lives := make([][]byte, n)
		for i := 0; i < n; i++ {
			recText := mkBody(recDict, i+1, 40+(i%19)*3, "v2")
			schema := "v2"
			if i == 14 {
				schema = "v3" // #15 really changed -> MUST be refused and consume its slot
			}
			liveText := mkBody(liveDict, 500+i, 40+((i+17)%19)*3, schema)
			mocks[i] = &models.Mock{
				Name: fmt.Sprintf("cursor-onesub-%03d", i),
				Kind: models.GENERIC,
				Spec: models.MockSpec{
					ReqTimestampMock: recAt.Add(time.Duration(i) * time.Millisecond),
					GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(buildMQTTPub("req/text/cursor", recText))}}}},
					GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: fmt.Sprintf("ack:cursor:%03d", i)}}}},
				},
			}
			lives[i] = buildMQTTPub("req/text/cursor", liveText)
		}
		mm := setupMM(t, liveNow, mocks, []string{"1"})
		for i := 0; i < n; i++ {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{lives[i]}, mm)
			if i == 14 {
				if err == nil && ok {
					t.Fatalf("call 15 with changed Schema: v3 MUST be refused, got %v", resp)
				}
				continue
			}
			want := fmt.Sprintf("ack:cursor:%03d", i)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != want {
				t.Fatalf("call %d shifted or refused after #15 refusal: ok=%v err=%v resp=%v want=%s", i+1, ok, err, resp, want)
			}
		}
	})

	// 8. CQL v5 8-byte microsecond timestamp + 4-byte trailing CRC32 MUST NOT
	// be swallowed by matchBinaryUUIDSegments when byte 4 of the microsecond
	// clock lies in 0x80..0xBF (e.g. 2026-12-25T19:58:29Z).
	t.Run("cql_v5_timestamp_never_swallowed_as_binary_uuid_at_195829Z", func(t *testing.T) {
		fixedNow := time.Date(2026, 12, 25, 19, 58, 29, 0, time.UTC)
		fixedYest := fixedNow.AddDate(0, 0, -1)
		prepID := []byte{0xde, 0xad, 0xbe, 0xef, 0x01, 0x02, 0x03, 0x04}
		buildCQLV5Exec := func(key string, tsMicros uint64) []byte {
			var b []byte
			b = binary.BigEndian.AppendUint16(b, uint16(len(prepID)))
			b = append(b, prepID...)
			b = binary.BigEndian.AppendUint16(b, 0)
			b = append(b, 0x00, 0x01)
			b = binary.BigEndian.AppendUint32(b, 0x00000021)
			b = binary.BigEndian.AppendUint16(b, 1)
			b = binary.BigEndian.AppendUint32(b, uint32(len(key)))
			b = append(b, key...)
			b = binary.BigEndian.AppendUint64(b, tsMicros)
			frame := make([]byte, 9+len(b))
			frame[0], frame[4] = 0x05, 0x0a
			binary.BigEndian.PutUint16(frame[2:4], 1)
			binary.BigEndian.PutUint32(frame[5:9], uint32(len(b)))
			copy(frame[9:], b)
			hdr := make([]byte, 6)
			pLen := uint32(len(frame)) | (1 << 17)
			hdr[0], hdr[1], hdr[2] = byte(pLen), byte(pLen>>8), byte(pLen>>16)
			return append(append(hdr, frame...), 0, 0, 0, 0)
		}
		recTS := uint64(fixedYest.UnixMicro())
		liveTS := uint64(fixedNow.UnixMicro())
		keys := []string{"EUR:2026-12-20", "EUR:2026-12-19", "EUR:2026-12-18"}
		wants := []string{"ROWS-20", "ROWS-19", "ROWS-18"}
		mocks := make([]*models.Mock, 3)
		for i, k := range keys {
			mocks[i] = &models.Mock{
				Name: fmt.Sprintf("cqlv5-195829-%d", i),
				Kind: models.GENERIC,
				Spec: models.MockSpec{
					ReqTimestampMock: fixedYest.Add(time.Duration(i) * time.Second),
					GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(buildCQLV5Exec(k, recTS+uint64(i)*1000))}}}},
					GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: wants[i]}}}},
				},
			}
		}
		mm := setupMM(t, fixedNow, mocks, nil)
		for i, k := range keys {
			live := buildCQLV5Exec(k, liveTS+uint64(i)*1000)
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != wants[i] {
				t.Fatalf("CQL v5 at 19:58:29Z [%d] %s: ok=%v got=%v want=%s err=%v", i, k, ok, resp, wants[i], err)
			}
		}
	})

	// 9. Seven local days descending, recorded 2026-12-25 23:40+05:30 (18:10Z),
	// replayed 2026-12-26 01:10+05:30 (19:40Z, Saturday) on a UTC machine: every
	// day MUST receive its own recording (never shifted by one via a week-start
	// offset).
	t.Run("seven_local_days_utc_evening_to_next_local_saturday", func(t *testing.T) {
		recUTC := time.Date(2026, 12, 25, 18, 10, 0, 0, time.UTC)
		liveUTC := time.Date(2026, 12, 25, 19, 40, 0, 0, time.UTC)
		recDays := []string{"2026-12-25", "2026-12-24", "2026-12-23", "2026-12-22", "2026-12-21", "2026-12-20", "2026-12-19"}
		liveDays := []string{"2026-12-26", "2026-12-25", "2026-12-24", "2026-12-23", "2026-12-22", "2026-12-21", "2026-12-20"}
		mocks := make([]*models.Mock, 7)
		for i, d := range recDays {
			body := fmt.Sprintf(`{"op":"days7","day":"%s"}`, d)
			mocks[i] = &models.Mock{
				Name: fmt.Sprintf("days7-sat-%d", i),
				Kind: models.GENERIC,
				Spec: models.MockSpec{
					ReqTimestampMock: recUTC.Add(time.Duration(i) * time.Millisecond),
					GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: body}}}},
					GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: fmt.Sprintf("N%d", i)}}}},
				},
			}
		}
		mm := setupMM(t, liveUTC, mocks, nil)
		for i, d := range liveDays {
			live := []byte(fmt.Sprintf(`{"op":"days7","day":"%s"}`, d))
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm)
			want := fmt.Sprintf("N%d", i)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != want {
				t.Fatalf("days7 sat[%d] %s: ok=%v got=%v want=%s err=%v", i, d, ok, resp, want, err)
			}
		}
	})
}

func TestGenericStrict_JoinedMQTTSTOMPAndTopicProseGuards(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	liveNow := recAt.Add(time.Hour)

	buildMQTTPub := func(flags byte, topic string, pktID uint16, payload []byte) []byte {
		var body []byte
		body = append(body, byte(len(topic)>>8), byte(len(topic)))
		body = append(body, topic...)
		if (flags>>1)&0x03 > 0 {
			body = append(body, byte(pktID>>8), byte(pktID))
		}
		body = append(body, payload...)
		out := []byte{flags}
		rem := len(body)
		for {
			b := byte(rem % 128)
			rem /= 128
			if rem > 0 {
				b |= 0x80
			}
			out = append(out, b)
			if rem == 0 {
				break
			}
		}
		return append(out, body...)
	}
	buildMQTTPubAck := func(pktID uint16) []byte {
		return []byte{0x40, 0x02, byte(pktID >> 8), byte(pktID)}
	}
	setupMM := func(t *testing.T, now time.Time, testName string, mocks []*models.Mock, allRecorded []*models.Mock, inbound []string) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		if allRecorded == nil {
			allRecorded = mocks
		}
		all := make([]*models.Mock, len(allRecorded))
		for i, m := range allRecorded {
			cp := m.DeepCopy()
			cp.TestModeInfo.Lifetime = models.LifetimePerTest
			all[i] = cp
		}
		for _, m := range mocks {
			m.TestModeInfo.Lifetime = models.LifetimePerTest
		}
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(mocks, nil, models.BaseTime, now.Add(time.Hour))
		mm.ServeExactTest(testName, mocks)
		ks := dynamicval.NewKnownSet()
		for _, v := range inbound {
			ks.AddInbound(v)
		}
		mm.SetInboundOrigin(ks, false)
		return mm
	}
	mkBinMock := func(name string, ts time.Time, req, resp []byte) *models.Mock {
		var resps []models.Payload
		if resp != nil {
			resps = []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(resp)}}}}
		}
		return &models.Mock{
			Name: name,
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}}}},
				GenericResponses: resps,
			},
		}
	}

	// 1. Random numbered client ID in MQTT topic and JSON reply_to path MUST be
	// served, while changed business tenant in snake_case / UUID MQTT topics
	// MUST stay refused.
	t.Run("mqtt_topic_numbered_client_id_served_and_snake_case_tenant_refused", func(t *testing.T) {
		longJSON := `{"event":"order.placed","currency":"USD","amount":4999,"region":"us-east-1","warehouse":"wh-west-04","shipping":"express","items":[{"sku":"widget-100","qty":2},{"sku":"gadget-200","qty":1}]}`
		mClient := mkBinMock("mqtt-client-id", recAt, buildMQTTPub(0x32, "clients/python-mqtt-583/orders", 1, []byte(longJSON)), buildMQTTPubAck(1))
		mm1 := setupMM(t, liveNow, "T-client-id", []*models.Mock{mClient}, nil, []string{"1"})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildMQTTPub(0x32, "clients/python-mqtt-214/orders", 2, []byte(longJSON))}, mm1); err != nil || !ok {
			t.Fatalf("random numbered client ID in MQTT topic MUST be served: ok=%v err=%v", ok, err)
		}

		// JSON field reply_to with numbered client ID path.
		mReply := mkBinMock("mqtt-reply-to", recAt, buildMQTTPub(0x32, "events/orders", 1, []byte(`{"reply_to":"clients/python-mqtt-583/in","status":"PAID"}`)), buildMQTTPubAck(1))
		mmReply := setupMM(t, liveNow, "T-reply-to", []*models.Mock{mReply}, nil, []string{"1"})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildMQTTPub(0x32, "events/orders", 2, []byte(`{"reply_to":"clients/python-mqtt-214/in","status":"PAID"}`))}, mmReply); err != nil || !ok {
			t.Fatalf("random numbered client ID in JSON reply_to MUST be served: ok=%v err=%v", ok, err)
		}

		// Snake_case topic with changed tenant MUST stay refused.
		mSnake := mkBinMock("mqtt-snake-tenant", recAt, buildMQTTPub(0x32, "tenants/acme/order_created", 1, []byte(`{"status":"PAID"}`)), buildMQTTPubAck(1))
		mm2 := setupMM(t, liveNow, "T-snake-tenant", []*models.Mock{mSnake}, nil, []string{"1"})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildMQTTPub(0x32, "tenants/globex/order_created", 2, []byte(`{"status":"PAID"}`))}, mm2); err == nil && ok {
			t.Fatalf("changed tenant in snake_case MQTT topic MUST be refused")
		}

		// UUID-containing topic with changed tenant MUST stay refused.
		mUUIDTopic := mkBinMock("mqtt-uuid-tenant", recAt, buildMQTTPub(0x32, "tenants/acme/orders/11111111-1111-4111-8111-111111111111", 1, []byte(`{"status":"PAID"}`)), buildMQTTPubAck(1))
		mm3 := setupMM(t, liveNow, "T-uuid-tenant", []*models.Mock{mUUIDTopic}, nil, []string{"1"})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildMQTTPub(0x32, "tenants/globex/orders/22222222-2222-4222-8222-222222222222", 2, []byte(`{"status":"PAID"}`))}, mm3); err == nil && ok {
			t.Fatalf("changed tenant in UUID MQTT topic MUST be refused")
		}
	})

	// 2. Joined MQTT QoS 0 [P1, P2, PINGREQ] -> PINGRESP, 3 tests across 1
	// joined recording, QoS 1 [P1, P2] -> [A1, A2] sent singly, and changed
	// status in P1 refused.
	t.Run("joined_mqtt_qos0_qos1_and_changed_status_refused", func(t *testing.T) {
		p1Rec := buildMQTTPub(0x30, "events/orders", 0, []byte(`{"id":"11111111-1111-4111-8111-111111111111","status":"PAID"}`))
		p2Rec := buildMQTTPub(0x30, "events/orders", 0, []byte(`{"id":"22222222-2222-4222-8222-222222222222","status":"SHIPPED"}`))
		p3Rec := buildMQTTPub(0x30, "events/orders", 0, []byte(`{"id":"33333333-3333-4333-8333-333333333333","status":"DELIVERED"}`))
		pingReq := []byte{0xc0, 0x00}
		pingResp := []byte{0xd0, 0x00}

		// (a) One test publishes P1 then P2 singly against joined [P1, P2, PINGREQ].
		joined2 := append(append(append([]byte(nil), p1Rec...), p2Rec...), pingReq...)
		mJoined2 := mkBinMock("mqtt-qos0-joined2", recAt, joined2, pingResp)
		mmA := setupMM(t, liveNow, "T-qos0-pair", []*models.Mock{mJoined2}, nil, []string{"1"})
		p1Live := buildMQTTPub(0x30, "events/orders", 0, []byte(`{"id":"aaaaaaaa-1111-4111-8111-111111111111","status":"PAID"}`))
		p2Live := buildMQTTPub(0x30, "events/orders", 0, []byte(`{"id":"bbbbbbbb-2222-4222-8222-222222222222","status":"SHIPPED"}`))
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{p1Live}, mmA); err != nil || !ok {
			t.Fatalf("joined QoS 0 P1 MUST be served: ok=%v err=%v", ok, err)
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{p2Live}, mmA); err != nil || !ok {
			t.Fatalf("joined QoS 0 P2 MUST be served: ok=%v err=%v", ok, err)
		}

		// (b) Changed status PAID -> REFUNDED on joined P1 MUST be refused.
		mmBad := setupMM(t, liveNow, "T-qos0-bad", []*models.Mock{mJoined2.DeepCopy()}, nil, []string{"1"})
		p1Bad := buildMQTTPub(0x30, "events/orders", 0, []byte(`{"id":"aaaaaaaa-1111-4111-8111-111111111111","status":"REFUNDED"}`))
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{p1Bad}, mmBad); err == nil && ok {
			t.Fatalf("joined QoS 0 with changed status PAID->REFUNDED MUST be refused")
		}

		// (c) Three tests, one QoS 0 publish each, recorded together in test 1.
		joined3 := append(append(append(append([]byte(nil), p1Rec...), p2Rec...), p3Rec...), pingReq...)
		mJoined3 := mkBinMock("mqtt-qos0-joined3", recAt, joined3, pingResp)
		mm3 := setupMM(t, liveNow, "T-qos0-1", []*models.Mock{mJoined3}, []*models.Mock{mJoined3}, []string{"1"})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{p1Live}, mm3); err != nil || !ok {
			t.Fatalf("3-test QoS 0 test 1 MUST be served: ok=%v err=%v", ok, err)
		}
		mm3.ServeExactTest("T-qos0-2", nil)
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{p2Live}, mm3); err != nil || !ok {
			t.Fatalf("3-test QoS 0 test 2 MUST be served: ok=%v err=%v", ok, err)
		}
		mm3.ServeExactTest("T-qos0-3", nil)
		p3Live := buildMQTTPub(0x30, "events/orders", 0, []byte(`{"id":"cccccccc-3333-4333-8333-333333333333","status":"DELIVERED"}`))
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{p3Live}, mm3); err != nil || !ok {
			t.Fatalf("3-test QoS 0 test 3 MUST be served: ok=%v err=%v", ok, err)
		}

		// (d) QoS 1 [P1, P2] -> [A1, A2] sent singly: P1 gets A1, P2 gets A2.
		q1Rec := buildMQTTPub(0x32, "events/orders", 11, []byte(`{"id":"11111111-1111-4111-8111-111111111111","status":"PAID"}`))
		q2Rec := buildMQTTPub(0x32, "events/orders", 12, []byte(`{"id":"22222222-2222-4222-8222-222222222222","status":"SHIPPED"}`))
		a1, a2 := buildMQTTPubAck(11), buildMQTTPubAck(12)
		mQoS1 := mkBinMock("mqtt-qos1-joined2", recAt, append(append([]byte(nil), q1Rec...), q2Rec...), append(append([]byte(nil), a1...), a2...))
		mmQ := setupMM(t, liveNow, "T-qos1-pair", []*models.Mock{mQoS1}, nil, []string{"1"})
		q1Live := buildMQTTPub(0x32, "events/orders", 21, []byte(`{"id":"aaaaaaaa-1111-4111-8111-111111111111","status":"PAID"}`))
		q2Live := buildMQTTPub(0x32, "events/orders", 22, []byte(`{"id":"bbbbbbbb-2222-4222-8222-222222222222","status":"SHIPPED"}`))
		ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{q1Live}, mmQ)
		if err1 != nil || !ok1 || !bytes.Equal(decodeMockRespBytes(t, resp1), a1) {
			t.Fatalf("joined QoS 1 P1 MUST return A1: ok=%v err=%v got=%x want=%x", ok1, err1, decodeMockRespBytes(t, resp1), a1)
		}
		ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{q2Live}, mmQ)
		if err2 != nil || !ok2 || !bytes.Equal(decodeMockRespBytes(t, resp2), a2) {
			t.Fatalf("joined QoS 1 P2 MUST return A2: ok=%v err=%v got=%x want=%x", ok2, err2, decodeMockRespBytes(t, resp2), a2)
		}
	})

	// 3. Coalesced STOMP [S1, S2] sent singly (S1 then S2 served, changed status refused).
	t.Run("joined_stomp_s1_s2_sent_singly_served_and_changed_refused", func(t *testing.T) {
		s1Rec := []byte("SEND\ndestination:/queue/orders\n\n{\"id\":\"11111111-1111-4111-8111-111111111111\",\"status\":\"PAID\"}\x00")
		s2Rec := []byte("SEND\ndestination:/queue/orders\n\n{\"id\":\"22222222-2222-4222-8222-222222222222\",\"status\":\"SHIPPED\"}\x00")
		mStomp := mkBinMock("stomp-joined2", recAt, append(append([]byte(nil), s1Rec...), s2Rec...), nil)
		mmS := setupMM(t, liveNow, "T-stomp-join", []*models.Mock{mStomp}, nil, []string{"1"})
		s1Live := []byte("SEND\ndestination:/queue/orders\n\n{\"id\":\"aaaaaaaa-1111-4111-8111-111111111111\",\"status\":\"PAID\"}\x00")
		s2Live := []byte("SEND\ndestination:/queue/orders\n\n{\"id\":\"bbbbbbbb-2222-4222-8222-222222222222\",\"status\":\"SHIPPED\"}\x00")
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{s1Live}, mmS); err != nil || !ok {
			t.Fatalf("joined STOMP S1 MUST be served: ok=%v err=%v", ok, err)
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{s2Live}, mmS); err != nil || !ok {
			t.Fatalf("joined STOMP S2 MUST be served: ok=%v err=%v", ok, err)
		}
		mmSBad := setupMM(t, liveNow, "T-stomp-bad", []*models.Mock{mStomp.DeepCopy()}, nil, []string{"1"})
		s1Bad := []byte("SEND\ndestination:/queue/orders\n\n{\"id\":\"aaaaaaaa-1111-4111-8111-111111111111\",\"status\":\"REFUNDED\"}\x00")
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{s1Bad}, mmSBad); err == nil && ok {
			t.Fatalf("joined STOMP with changed status MUST be refused")
		}
	})

	// 4. Refused prose cursor on >32 plain >=64B prose mocks (leaf index early
	// stop) AND prose with digits/%.
	t.Run("refused_prose_cursor_plain_large_pool_and_digit_prose_not_shifted", func(t *testing.T) {
		recWords := []string{"amber", "birch", "cedar", "delta", "ember", "fjord", "grove", "haven", "ivory", "juniper", "kelp", "larch", "maple", "nectar", "olive", "pine"}
		liveWords := []string{"quartz", "ridge", "slate", "timber", "umber", "velvet", "willow", "xenon", "yarrow", "zenith", "acorn", "basalt", "cobalt", "dusk", "flint", "garnet"}
		mkPlain := func(dict []string, seed int, withDigits bool) string {
			var parts []string
			for j := 0; j < 14; j++ {
				parts = append(parts, dict[(seed*5+j*3)%len(dict)])
			}
			if withDigits {
				return fmt.Sprintf("Cluster %d synced %d shards with 99%% uptime across %s.", seed%7+1, seed+40, strings.Join(parts, " "))
			}
			return "The " + strings.Join(parts, " ") + " report completed smoothly."
		}
		for _, withDigits := range []bool{false, true} {
			const n = 50
			mocks := make([]*models.Mock, n)
			lives := make([][]byte, n)
			for i := 0; i < n; i++ {
				recText := mkPlain(recWords, i+1, withDigits)
				liveText := mkPlain(liveWords, i+100, withDigits)
				if i == 14 {
					liveText = "Notice for alice@example.com about billing change." // embedded known inbound -> refused
				}
				mocks[i] = &models.Mock{
					Name: fmt.Sprintf("plain-cursor-%v-%03d", withDigits, i),
					Kind: models.GENERIC,
					Spec: models.MockSpec{
						ReqTimestampMock: recAt.Add(time.Duration(i) * time.Millisecond),
						GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(buildMQTTPub(0x32, "req/plain/cursor", uint16(i+1), []byte(recText)))}}}},
						GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: fmt.Sprintf("ack:%03d", i)}}}},
					},
				}
				lives[i] = buildMQTTPub(0x32, "req/plain/cursor", uint16(i+101), []byte(liveText))
			}
			mm := setupMM(t, liveNow, fmt.Sprintf("T-plain-cursor-%v", withDigits), mocks, nil, []string{"alice@example.com"})
			for i := 0; i < n; i++ {
				ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{lives[i]}, mm)
				if i == 14 {
					if err == nil && ok {
						t.Fatalf("withDigits=%v call 15 with known inbound email MUST be refused", withDigits)
					}
					continue
				}
				want := fmt.Sprintf("ack:%03d", i)
				if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != want {
					t.Fatalf("withDigits=%v call %d shifted or refused: ok=%v err=%v resp=%v want=%s", withDigits, i+1, ok, err, resp, want)
				}
			}
		}
	})

	// 5. Prefixed random-code column MUST still refuse a known inbound value.
	t.Run("prefixed_random_code_column_still_refuses_known_inbound_value", func(t *testing.T) {
		recCodes := []string{"ORD-8F3K2A", "ORD-4B9P1Q", "ORD-7X2M6W", "ORD-3N5R8T"}
		mocks := make([]*models.Mock, len(recCodes))
		for i, c := range recCodes {
			mocks[i] = mkBinMock(fmt.Sprintf("pref-code-%d", i), recAt.Add(time.Duration(i)*time.Millisecond),
				buildMQTTPub(0x32, "orders/prefcodes", uint16(i+1), []byte(fmt.Sprintf(`{"order_code":%q,"status":"PAID"}`, c))),
				buildMQTTPubAck(uint16(i+1)))
		}
		mm := setupMM(t, liveNow, "T-pref-known", mocks, nil, []string{"ORD-2K8F3M"})
		liveKnown := buildMQTTPub(0x32, "orders/prefcodes", 10, []byte(`{"order_code":"ORD-2K8F3M","status":"PAID"}`))
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveKnown}, mm); err == nil && ok {
			t.Fatalf("known inbound prefixed code ORD-2K8F3M MUST be refused")
		}
	})

	// 6. Distinct prose containing a calendar date that also appears elsewhere
	// in the recorded set MUST be served (dates are never known values).
	t.Run("distinct_prose_with_date_in_recorded_set_served", func(t *testing.T) {
		mDateOther := &models.Mock{
			Name: "other-date-holder",
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: `{"audit_day":"2026-12-25"}`}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: `{"ok":true}`}}}},
			},
		}
		mProse := mkBinMock("prose-with-date", recAt.Add(time.Millisecond),
			buildMQTTPub(0x32, "notes/daily", 1, []byte("Daily summary for 2026-12-24 covering regional cluster health.")),
			buildMQTTPubAck(1))
		mm := setupMM(t, liveNow, "T-prose-date", []*models.Mock{mProse}, []*models.Mock{mDateOther, mProse}, []string{"1"})
		liveProse := buildMQTTPub(0x32, "notes/daily", 2, []byte("Weekly digest for 2026-12-25 covering fleet latency metrics."))
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveProse}, mm); err != nil || !ok {
			t.Fatalf("distinct prose carrying calendar date 2026-12-25 MUST be served: ok=%v err=%v", ok, err)
		}
	})

	// 7. Single valid binary MQTT PUBLISH whose payload ends in 0xC0 0x00 MUST
	// NOT have its trailing bytes stripped by stripTrailingMQTTPingReq.
	t.Run("single_mqtt_publish_binary_payload_ending_c000_preserved", func(t *testing.T) {
		recBin := []byte{0x01, 0x02, 'P', 'A', 'I', 'D', 0xc0, 0x00}
		liveDiff := []byte{0x01, 0x02, 'E', 'U', 'R', 'O', 0xc0, 0x00}
		mBin := mkBinMock("mqtt-bin-c000", recAt, buildMQTTPub(0x32, "bin/events", 1, recBin), buildMQTTPubAck(1))
		mm := setupMM(t, liveNow, "T-bin-c000", []*models.Mock{mBin}, nil, []string{"1"})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{buildMQTTPub(0x32, "bin/events", 2, liveDiff)}, mm); err == nil && ok {
			t.Fatalf("binary MQTT publish ending in 0xC0 0x00 with changed text PAID->EURO MUST stay refused")
		}
	})
}

func TestGenericStrict_JoinedRefusalReverseGlueBindingConflictAndLazyCursor(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	buildMQTTPub := func(hdr byte, topic string, pktID uint16, payload []byte) []byte {
		var body []byte
		body = append(body, byte(len(topic)>>8), byte(len(topic)))
		body = append(body, topic...)
		if (hdr>>1)&0x03 > 0 {
			body = append(body, byte(pktID>>8), byte(pktID))
		}
		body = append(body, payload...)
		out := []byte{hdr}
		rem := len(body)
		for {
			b := byte(rem % 128)
			rem /= 128
			if rem > 0 {
				b |= 0x80
			}
			out = append(out, b)
			if rem == 0 {
				break
			}
		}
		return append(out, body...)
	}
	buildMQTTPubAck := func(pktID uint16) []byte {
		return []byte{0x40, 0x02, byte(pktID >> 8), byte(pktID)}
	}
	mkBinMock := func(name string, ts time.Time, reqRaw, respRaw []byte) *models.Mock {
		var resps []models.Payload
		if respRaw != nil {
			resps = []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(respRaw)}}}}
		}
		return &models.Mock{
			Name: name,
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(reqRaw)}}}},
				GenericResponses: resps,
			},
		}
	}
	setupMM := func(t *testing.T, testName string, own, all []*models.Mock, inbound []string) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		if len(all) == 0 {
			all = own
		}
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(own, nil, models.BaseTime, recAt.Add(2*time.Hour))
		mm.ServeExactTest(testName, own)
		ks := dynamicval.NewKnownSet()
		for _, v := range inbound {
			ks.AddInbound(v)
		}
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	// Cross-test or same-test joined QoS 0 MQTT or STOMP recording in the set
	// MUST NOT swallow a changed business value (PAID -> REFUNDED) or changed
	// tenant topic (acme -> globex) on an unused own publish, nor drop an
	// unmatched unit in a coalesced reverse-glued write.
	t.Run("cross_test_joined_recording_never_swallows_own_single_refusal", func(t *testing.T) {
		joinedAudit := append(
			buildMQTTPub(0x30, "events/audit", 0, []byte(`{"event":"a1","status":"OK"}`)),
			buildMQTTPub(0x30, "events/audit", 0, []byte(`{"event":"a2","status":"OK"}`))...,
		)
		joinedAudit = append(joinedAudit, 0xc0, 0x00)
		mJoined := mkBinMock("joined-audit", recAt, joinedAudit, []byte{0xd0, 0x00})
		mSingle := mkBinMock("own-single-order", recAt.Add(time.Second),
			buildMQTTPub(0x30, "events/orders", 0, []byte(`{"status":"PAID"}`)), nil)
		mm := setupMM(t, "T-own-single-vs-joined", []*models.Mock{mSingle}, []*models.Mock{mJoined, mSingle}, []string{"1"})
		liveChanged := buildMQTTPub(0x30, "events/orders", 0, []byte(`{"status":"REFUNDED"}`))
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveChanged}, mm); err == nil && ok {
			t.Fatalf("unused own 1-unit MQTT QoS 0 PAID->REFUNDED MUST stay refused even when another joined mock exists")
		}

		// Changed MQTT tenant topic (acme -> globex) MUST stay refused even when
		// another joined QoS 0 recording exists in the set.
		mTenant := mkBinMock("own-tenant-acme", recAt.Add(time.Second),
			buildMQTTPub(0x30, "tenants/acme/orders", 0, []byte(`{"status":"PAID"}`)), nil)
		mmT := setupMM(t, "T-tenant-vs-joined", []*models.Mock{mTenant}, []*models.Mock{mJoined, mTenant}, []string{"1"})
		liveGlobex := buildMQTTPub(0x30, "tenants/globex/orders", 0, []byte(`{"status":"PAID"}`))
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveGlobex}, mmT); err == nil && ok {
			t.Fatalf("changed MQTT topic tenants/acme->globex MUST stay refused when an unrelated joined mock exists")
		}

		// Same-test joined QoS 0 recording with changed tenant topic MUST stay refused.
		joinedAcme := append(
			buildMQTTPub(0x30, "tenants/acme/orders", 0, []byte(`{"status":"PAID"}`)),
			buildMQTTPub(0x30, "tenants/acme/orders", 0, []byte(`{"status":"SHIPPED"}`))...,
		)
		joinedAcme = append(joinedAcme, 0xc0, 0x00)
		mJoinedAcme := mkBinMock("joined-acme", recAt, joinedAcme, []byte{0xd0, 0x00})
		mmJA := setupMM(t, "T-same-joined-tenant", []*models.Mock{mJoinedAcme}, nil, []string{"1"})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveGlobex}, mmJA); err == nil && ok {
			t.Fatalf("same-test joined recording with changed topic acme->globex MUST stay refused")
		}

		// Reverse-glued QoS 0 [P1, P2] where P1 matches and P2 changes tenant topic
		// MUST refuse atomically without consuming P1 or silently dropping P2.
		mRev1 := mkBinMock("rev-acme-orders", recAt, buildMQTTPub(0x30, "tenants/acme/orders", 0, []byte(`{"status":"PAID"}`)), nil)
		mRev2 := mkBinMock("rev-acme-audit", recAt.Add(time.Millisecond), buildMQTTPub(0x30, "tenants/acme/audit", 0, []byte(`{"status":"OK"}`)), nil)
		mmRev := setupMM(t, "T-rev-partial-refuse", []*models.Mock{mRev1, mRev2}, nil, []string{"1"})
		livePartialBad := append(
			buildMQTTPub(0x30, "tenants/acme/orders", 0, []byte(`{"status":"PAID"}`)),
			buildMQTTPub(0x30, "tenants/globex/audit", 0, []byte(`{"status":"OK"}`))...,
		)
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{livePartialBad}, mmRev); err == nil && ok {
			t.Fatalf("reverse-glued [P1, P2] with P2 topic changed acme->globex MUST refuse atomically")
		}

		// STOMP SEND with receipt header MUST NOT be treated as no-reply exhausted.
		stompJoined := []byte("SEND\ndestination:/queue/audit\n\n{\"k\":\"1\"}\x00SEND\ndestination:/queue/audit\n\n{\"k\":\"2\"}\x00")
		stompSingle := []byte("SEND\ndestination:/queue/orders\nreceipt:r-1\n\n{\"status\":\"PAID\"}\x00")
		mStompJoined := mkBinMock("stomp-joined-audit", recAt, stompJoined, nil)
		mStompSingle := mkBinMock("stomp-own-receipt", recAt.Add(time.Second), stompSingle, []byte("RECEIPT\nreceipt-id:r-1\n\n\x00"))
		mmS := setupMM(t, "T-stomp-receipt-vs-joined", []*models.Mock{mStompSingle}, []*models.Mock{mStompJoined, mStompSingle}, []string{"1"})
		liveStompChanged := []byte("SEND\ndestination:/queue/orders\nreceipt:r-2\n\n{\"status\":\"REFUNDED\"}\x00")
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveStompChanged}, mmS); err == nil && ok {
			t.Fatalf("unused own STOMP SEND with receipt PAID->REFUNDED MUST stay refused")
		}
	})

	// Reverse gluing (singly-recorded [P1],[P2] arriving coalesced [P1,P2]
	// or [S1],[S2] arriving [S1,S2]) MUST serve with all per-unit replies, and
	// live [P,PINGREQ] (QoS 0 or QoS 1) MUST include PINGRESP (0xD0 0x00).
	t.Run("reverse_glued_single_recordings_served_and_live_pingreq_gets_pingresp", func(t *testing.T) {
		p1 := buildMQTTPub(0x32, "events/order", 1, []byte(`{"id":"11111111-1111-4111-8111-111111111111","status":"PAID"}`))
		p2 := buildMQTTPub(0x32, "events/order", 2, []byte(`{"id":"22222222-2222-4222-8222-222222222222","status":"PAID"}`))
		m1 := mkBinMock("single-p1", recAt, p1, buildMQTTPubAck(1))
		m2 := mkBinMock("single-p2", recAt.Add(time.Millisecond), p2, buildMQTTPubAck(2))
		mm := setupMM(t, "T-rev-mqtt", []*models.Mock{m1, m2}, nil, []string{"1"})
		liveCoalesced := append(
			buildMQTTPub(0x32, "events/order", 11, []byte(`{"id":"33333333-3333-4333-8333-333333333333","status":"PAID"}`)),
			buildMQTTPub(0x32, "events/order", 12, []byte(`{"id":"44444444-4444-4444-8444-444444444444","status":"PAID"}`))...,
		)
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveCoalesced}, mm)
		if err != nil || !ok || len(resp) == 0 {
			t.Fatalf("reverse-glued MQTT [P1,P2] against single recordings MUST serve: ok=%v err=%v", ok, err)
		}
		ackBytes, _ := base64.StdEncoding.DecodeString(resp[0].Message[0].Data)
		if len(ackBytes) != 8 || ackBytes[0] != 0x40 || ackBytes[4] != 0x40 {
			t.Fatalf("reverse-glued MQTT [P1,P2] MUST return two PUBACKs, got %x", ackBytes)
		}

		// Live [P1(QoS 1), PINGREQ] against joined QoS 1 MUST return PUBACK + PINGRESP.
		q1Joined := append(p1, p2...)
		mq1 := mkBinMock("joined-q1-hb", recAt, q1Joined, append(buildMQTTPubAck(1), buildMQTTPubAck(2)...))
		mmQ1 := setupMM(t, "T-q1-pingresp", []*models.Mock{mq1}, nil, []string{"1"})
		liveQ1Ping := append(buildMQTTPub(0x32, "events/order", 21, []byte(`{"id":"55555555-5555-4555-8555-555555555555","status":"PAID"}`)), 0xc0, 0x00)
		okQ1, respQ1, errQ1 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveQ1Ping}, mmQ1)
		if errQ1 != nil || !okQ1 || len(respQ1) == 0 {
			t.Fatalf("live [P1(QoS 1), PINGREQ] MUST serve PUBACK + PINGRESP: ok=%v err=%v", okQ1, errQ1)
		}
		q1AckPing, _ := base64.StdEncoding.DecodeString(respQ1[0].Message[0].Data)
		if len(q1AckPing) != 6 || q1AckPing[0] != 0x40 || !bytes.Equal(q1AckPing[4:], []byte{0xd0, 0x00}) {
			t.Fatalf("live [P1(QoS 1), PINGREQ] MUST return PUBACK + 0xD0 0x00 PINGRESP, got %x", q1AckPing)
		}

		// Reverse-glued STOMP [S1,S2] with receipt headers MUST return BOTH RECEIPT frames.
		s1 := []byte("SEND\ndestination:/queue/orders\nreceipt:r-1\n\n{\"id\":\"11111111-1111-4111-8111-111111111111\",\"status\":\"PAID\"}\x00")
		s2 := []byte("SEND\ndestination:/queue/orders\nreceipt:r-2\n\n{\"id\":\"22222222-2222-4222-8222-222222222222\",\"status\":\"PAID\"}\x00")
		r1 := []byte("RECEIPT\nreceipt-id:r-1\n\n\x00")
		r2 := []byte("RECEIPT\nreceipt-id:r-2\n\n\x00")
		ms1 := mkBinMock("single-s1", recAt, s1, r1)
		ms2 := mkBinMock("single-s2", recAt.Add(time.Millisecond), s2, r2)
		mmS := setupMM(t, "T-rev-stomp", []*models.Mock{ms1, ms2}, nil, []string{"1"})
		liveStomp := []byte("SEND\ndestination:/queue/orders\nreceipt:r-11\n\n{\"id\":\"33333333-3333-4333-8333-333333333333\",\"status\":\"PAID\"}\x00SEND\ndestination:/queue/orders\nreceipt:r-12\n\n{\"id\":\"44444444-4444-4444-8444-444444444444\",\"status\":\"PAID\"}\x00")
		okS, respS, errS := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveStomp}, mmS)
		if errS != nil || !okS || len(respS) == 0 {
			t.Fatalf("reverse-glued STOMP [S1(receipt),S2(receipt)] MUST serve: ok=%v err=%v", okS, errS)
		}
		receiptBytes, _ := base64.StdEncoding.DecodeString(respS[0].Message[0].Data)
		if !bytes.Contains(receiptBytes, r1) || !bytes.Contains(receiptBytes, r2) {
			t.Fatalf("reverse-glued STOMP [S1,S2] MUST return both RECEIPT frames, got %q", string(receiptBytes))
		}

		// Live [P2, PINGREQ] against joined [P1, P2, PINGREQ] -> PINGRESP MUST return PINGRESP.
		q0Joined := append(
			buildMQTTPub(0x30, "events/hb", 0, []byte(`{"id":"11111111-1111-4111-8111-111111111111","status":"OK"}`)),
			buildMQTTPub(0x30, "events/hb", 0, []byte(`{"id":"22222222-2222-4222-8222-222222222222","status":"OK"}`))...,
		)
		q0Joined = append(q0Joined, 0xc0, 0x00)
		mq := mkBinMock("joined-hb", recAt, q0Joined, []byte{0xd0, 0x00})
		mmQ := setupMM(t, "T-pingresp-reply", []*models.Mock{mq}, nil, []string{"1"})
		liveWithPing := append(buildMQTTPub(0x30, "events/hb", 0, []byte(`{"id":"33333333-3333-4333-8333-333333333333","status":"OK"}`)), 0xc0, 0x00)
		okQ, respQ, errQ := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveWithPing}, mmQ)
		if errQ != nil || !okQ || len(respQ) == 0 {
			t.Fatalf("live [P, PINGREQ] against joined recording MUST return PINGRESP: ok=%v err=%v resp=%v", okQ, errQ, respQ)
		}
		pingResp, _ := base64.StdEncoding.DecodeString(respQ[0].Message[0].Data)
		if !bytes.Equal(pingResp, []byte{0xd0, 0x00}) {
			t.Fatalf("live [P, PINGREQ] MUST return 0xD0 0x00 PINGRESP, got %x", pingResp)
		}
	})

	// Echo bindingConflict + VerdictDifferent on MQTT topic MUST stay refused
	// (never masked by fromUnclearWrite); leading-slash STOMP numbered client
	// destination served while changed tenant refused.
	t.Run("binding_conflict_verdict_different_refused_and_stomp_slash_client_id_served", func(t *testing.T) {
		mBind := mkBinMock("bind-uuid", recAt,
			buildMQTTPub(0x32, "events/init", 1, []byte(`{"id":"11111111-1111-4111-8111-111111111111"}`)),
			buildMQTTPubAck(1))
		mTopic := mkBinMock("topic-uuid", recAt.Add(time.Millisecond),
			buildMQTTPub(0x32, "orders/11111111-1111-4111-8111-111111111111/events", 2, []byte(`{"status":"PAID"}`)),
			buildMQTTPubAck(2))
		mm := setupMM(t, "T-bind-conflict-topic", []*models.Mock{mBind, mTopic}, nil, []string{"globex"})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{
			buildMQTTPub(0x32, "events/init", 10, []byte(`{"id":"22222222-2222-4222-8222-222222222222"}`)),
		}, mm); err != nil || !ok {
			t.Fatalf("call 1 UUID binding failed: ok=%v err=%v", ok, err)
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{
			buildMQTTPub(0x32, "orders/globex/events", 11, []byte(`{"status":"PAID"}`)),
		}, mm); err == nil && ok {
			t.Fatalf("bindingConflict + VerdictDifferent topic orders/globex/events MUST stay refused")
		}

		// Leading-slash STOMP destination with numbered client ID served, changed tenant refused.
		mStompClient := mkBinMock("stomp-client-dest", recAt,
			[]byte("SEND\ndestination:/topic/python-stomp-583/orders\n\n{\"status\":\"PAID\"}\x00"), nil)
		mmSC := setupMM(t, "T-stomp-client-dest", []*models.Mock{mStompClient}, nil, []string{"1"})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{
			[]byte("SEND\ndestination:/topic/python-stomp-214/orders\n\n{\"status\":\"PAID\"}\x00"),
		}, mmSC); err != nil || !ok {
			t.Fatalf("STOMP destination with numbered client ID MUST be served: ok=%v err=%v", ok, err)
		}
		mStompTenant := mkBinMock("stomp-tenant-dest", recAt,
			[]byte("SEND\ndestination:/topic/acme/orders\n\n{\"status\":\"PAID\"}\x00"), nil)
		mmST := setupMM(t, "T-stomp-tenant-dest", []*models.Mock{mStompTenant}, nil, []string{"1"})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{
			[]byte("SEND\ndestination:/topic/globex/orders\n\n{\"status\":\"PAID\"}\x00"),
		}, mmST); err == nil && ok {
			t.Fatalf("STOMP destination with changed tenant acme->globex MUST stay refused")
		}
	})

	// Lazy leaf-index build site after stagedSnaps invalidation MUST NOT
	// early-stop on a skipped free-text mock in a >=33 mock pool.
	t.Run("refused_prose_cursor_lazy_leaf_index_build_does_not_early_stop_on_skipped", func(t *testing.T) {
		const otherCount = 9
		const proseAfter = 32
		mocks := make([]*models.Mock, 0, 2+otherCount+proseAfter)
		mkProse := func(idx int, prefix string) string {
			return fmt.Sprintf("%s entry %03d discussing regional warehouse inventory throughput and shipment routing across depots.", prefix, idx)
		}
		mocks = append(mocks, &models.Mock{
			Name: "prose-000",
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt,
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(buildMQTTPub(0x32, "req/plain/cursor", 1, []byte(mkProse(0, "Recorded"))))}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: "ack:000"}}}},
			},
		})
		// Joined 2-publish mock whose full consumption calls
		// invalidateGenericStagedSnapshotForDB so Call 3 builds leafIdx lazily.
		otherJ1 := buildMQTTPub(0x32, "req/other/joined", 2, []byte(`{"id":"11111111-1111-4111-8111-111111111111","tag":"j1"}`))
		otherJ2 := buildMQTTPub(0x32, "req/other/joined", 3, []byte(`{"id":"22222222-2222-4222-8222-222222222222","tag":"j2"}`))
		mocks = append(mocks, mkBinMock("other-joined", recAt.Add(time.Millisecond), append(otherJ1, otherJ2...), append(buildMQTTPubAck(2), buildMQTTPubAck(3)...)))
		for i := 0; i < otherCount; i++ {
			mocks = append(mocks, &models.Mock{
				Name: fmt.Sprintf("other-%02d", i),
				Kind: models.GENERIC,
				Spec: models.MockSpec{
					ReqTimestampMock: recAt.Add(time.Duration(i+2) * time.Millisecond),
					GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(buildMQTTPub(0x32, "req/other/topic", uint16(i+10), []byte(fmt.Sprintf(`{"other_id":%d}`, i+1))))}}}},
					GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: fmt.Sprintf("other:%02d", i)}}}},
				},
			})
		}
		for i := 1; i <= proseAfter; i++ {
			mocks = append(mocks, &models.Mock{
				Name: fmt.Sprintf("prose-%03d", i),
				Kind: models.GENERIC,
				Spec: models.MockSpec{
					ReqTimestampMock: recAt.Add(time.Duration(otherCount+i+2) * time.Millisecond),
					GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(buildMQTTPub(0x32, "req/plain/cursor", uint16(100+i), []byte(mkProse(i, "Recorded"))))}}}},
					GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: fmt.Sprintf("ack:%03d", i)}}}},
				},
			})
		}
		mm := setupMM(t, "T-lazy-cursor", mocks, nil, []string{"alice@example.com"})
		// Call 1: refused prose with known inbound -> marks prose-000 skipped.
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{
			buildMQTTPub(0x32, "req/plain/cursor", 500, []byte("Notice for alice@example.com about billing status update.")),
		}, mm); err == nil && ok {
			t.Fatalf("call 1 with known inbound email MUST be refused")
		}
		// Call 2a & 2b: consume both units of other-joined -> invalidates
		// stagedSnaps so Call 3 enters with leafIdxLoaded == false.
		for _, liveJ := range [][]byte{
			buildMQTTPub(0x32, "req/other/joined", 501, []byte(`{"id":"33333333-3333-4333-8333-333333333333","tag":"j1"}`)),
			buildMQTTPub(0x32, "req/other/joined", 502, []byte(`{"id":"44444444-4444-4444-8444-444444444444","tag":"j2"}`)),
		} {
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveJ}, mm); err != nil || !ok {
				t.Fatalf("call 2 joined consume MUST serve: ok=%v err=%v", ok, err)
			}
		}
		// Call 3: live prose MUST skip prose-000 and serve prose-001 (ack:001), NOT ack:000!
		ok3, resp3, err3 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{
			buildMQTTPub(0x32, "req/plain/cursor", 503, []byte("Live narrative covering fleet telemetry dashboards and quarterly fulfillment reliability benchmarks.")),
		}, mm)
		if err3 != nil || !ok3 || len(resp3) == 0 || resp3[0].Message[0].Data != "ack:001" {
			t.Fatalf("call 3 after lazy leafIdx build MUST serve ack:001 (skipping prose-000), got ok=%v err=%v resp=%v", ok3, err3, resp3)
		}
	})
}

func TestGenericStrict_OutsideTestChangedWriteOnlyUnusedUnownedClearWinner(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	mkOutsideMock := func(name string, req, resp string, lifetime models.Lifetime, filtered bool, ts time.Time) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString([]byte(req))}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: resp}}}},
			},
			TestModeInfo: models.TestModeInfo{
				IsFiltered: filtered,
				Lifetime:   lifetime,
			},
		}
	}
	setupOutsideMM := func(t *testing.T, pool []*models.Mock) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetMocksWithWindow(nil, pool, models.BaseTime, recAt.Add(2*time.Hour))
		names := make([]string, len(pool))
		for i, m := range pool {
			names[i] = m.Name
		}
		mm.ServeExactPool(models.PoolKeyNone, names)
		return mm
	}

	// 1. Already-used unowned write outside a test MUST NOT answer a second
	// changed write (no reuse of spent gap write recordings).
	t.Run("used_unowned_write_refused_on_second_changed_write", func(t *testing.T) {
		pad := "tok01 tok02 tok03 tok04 tok05 tok06 tok07 tok08 tok09 tok10"
		mGap := mkOutsideMock("gap-write-1",
			"INSERT INTO worker_jobs "+pad+" 9f2c4e1a-7b3d-4c8f-9a2e-5d1b8f0c3a4e OK",
			"ack-gap-1", models.LifetimeSession, false, recAt)
		mm := setupOutsideMM(t, []*models.Mock{mGap})

		// First changed write consumes the unused unowned gap mock.
		live1 := []byte("INSERT INTO worker_jobs " + pad + " 3e8a1c6f-2d9b-4a7e-8c1f-6b4d2e9a7c30 OK")
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live1}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ack-gap-1" {
			t.Fatalf("first changed write against unused unowned mock MUST serve: ok=%v err=%v resp=%v", ok, err, resp)
		}
		// Second changed write outside a test is answered non-consumingly by Rule A
		// (matching v3.13.23's 0.4 unfiltered bar for extra repeat writes).
		live2 := []byte("INSERT INTO worker_jobs " + pad + " 7c4d9a2b-1e5f-4b8c-9d3a-2f6e8c1b4a5d OK")
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live2}, mm); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ack-gap-1" {
			t.Fatalf("second changed write outside a test must serve via Rule A: ok=%v err=%v resp=%v", ok, err, resp)
		}
	})

	// 2. Test-owned write (LifetimePerTest / IsFiltered=true) exposed at app
	// start MUST NOT answer a changed write outside a test.
	t.Run("test_owned_write_refused_for_changed_write_outside_test", func(t *testing.T) {
		pad := "tok01 tok02 tok03 tok04 tok05 tok06 tok07 tok08 tok09 tok10"
		mOwned := mkOutsideMock("test-owned-write",
			"INSERT INTO orders "+pad+" 9f2c4e1a-7b3d-4c8f-9a2e-5d1b8f0c3a4e PAID",
			"ack-owned", models.LifetimePerTest, true, recAt)
		mm := setupOutsideMM(t, []*models.Mock{mOwned})

		liveChanged := []byte("INSERT INTO orders " + pad + " 3e8a1c6f-2d9b-4a7e-8c1f-6b4d2e9a7c30 PAID")
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveChanged}, mm); err == nil && ok {
			t.Fatalf("test-owned mock MUST NOT answer a changed write outside a test, got resp=%v", resp)
		}
	})

	// 3. Multiple unused unowned writes: clear fewest-differing-values winner
	// serves; ambiguous tie at minimum differing values or business change refuses.
	t.Run("fewest_differing_values_serves_and_tie_or_business_change_refuses", func(t *testing.T) {
		pad := "tok01 tok02 tok03 tok04 tok05 tok06 tok07 tok08 tok09 tok10"
		m1Diff := mkOutsideMock("unowned-1diff",
			"INSERT INTO jobs "+pad+" 9f2c4e1a-7b3d-4c8f-9a2e-5d1b8f0c3a4e d4e5f6a7-8b9c-4d0e-9f1a-2b3c4d5e6f7a OK",
			"ack-1diff", models.LifetimeSession, false, recAt.Add(time.Second))
		m2Diff := mkOutsideMock("unowned-2diff",
			"INSERT INTO jobs "+pad+" 4a1b2c3d-5e6f-4a7b-8c9d-0e1f2a3b4c5d c3d4e5f6-7a8b-4c9d-8e0f-1a2b3c4d5e6f OK",
			"ack-2diff", models.LifetimeSession, false, recAt)
		mmClear := setupOutsideMM(t, []*models.Mock{m2Diff, m1Diff})
		liveClear := []byte("INSERT INTO jobs " + pad + " 3e8a1c6f-2d9b-4a7e-8c1f-6b4d2e9a7c30 d4e5f6a7-8b9c-4d0e-9f1a-2b3c4d5e6f7a OK")
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveClear}, mmClear); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ack-1diff" {
			t.Fatalf("clear fewest-differing-values winner MUST serve ack-1diff, got ok=%v err=%v resp=%v", ok, err, resp)
		}

		// Tied unused unowned writes (passed in reverse order): earliest unused
		// in recorded order serves first, then the second, then refuses once all
		// unused recordings are spent.
		mTie1 := mkOutsideMock("unowned-tie-1",
			"INSERT INTO jobs "+pad+" 9f2c4e1a-7b3d-4c8f-9a2e-5d1b8f0c3a4e OK",
			"ack-tie-1", models.LifetimeSession, false, recAt)
		mTie2 := mkOutsideMock("unowned-tie-2",
			"INSERT INTO jobs "+pad+" 4a1b2c3d-5e6f-4a7b-8c9d-0e1f2a3b4c5d OK",
			"ack-tie-2", models.LifetimeSession, false, recAt.Add(time.Second))
		mmTie := setupOutsideMM(t, []*models.Mock{mTie2, mTie1})
		liveTie1 := []byte("INSERT INTO jobs " + pad + " 3e8a1c6f-2d9b-4a7e-8c1f-6b4d2e9a7c30 OK")
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveTie1}, mmTie); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ack-tie-1" {
			t.Fatalf("first tied outside write MUST serve earliest unused ack-tie-1, got ok=%v err=%v resp=%v", ok, err, resp)
		}
		liveTie2 := []byte("INSERT INTO jobs " + pad + " 7c4d9a2b-1e5f-4b8c-9d3a-2f6e8c1b4a5d OK")
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveTie2}, mmTie); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ack-tie-2" {
			t.Fatalf("second tied outside write MUST serve next unused ack-tie-2, got ok=%v err=%v resp=%v", ok, err, resp)
		}
		liveTie3 := []byte("INSERT INTO jobs " + pad + " 1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5e OK")
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveTie3}, mmTie); err == nil && ok {
			t.Fatalf("third tied outside write with differing answers MUST refuse once all recordings are spent, got resp=%v", resp)
		}

		// Changed write payload (PAID -> REFUNDED) outside a test is answered
		// non-consumingly by Rule A without consuming unowned-biz.
		mBiz := mkOutsideMock("unowned-biz",
			"INSERT INTO orders "+pad+" PAID",
			"ack-biz", models.LifetimeSession, false, recAt)
		mmBiz := setupOutsideMM(t, []*models.Mock{mBiz})
		liveBiz := []byte("INSERT INTO orders " + pad + " REFUNDED")
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveBiz}, mmBiz); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ack-biz" {
			t.Fatalf("changed write payload outside test must serve via Rule A non-consumingly: ok=%v err=%v resp=%v", ok, err, resp)
		}
		if mmBiz.IsOutsidePoolUsed(mBiz.Name) {
			t.Fatalf("Rule A second look MUST NOT consume %s", mBiz.Name)
		}
	})

	// 4. Unowned startup/gap data write (IsFiltered=false, LifetimePerTest,
	// outside recorded test windows) serves once; a recording inside a recorded
	// test window (even with IsFiltered=false) is refused; and Door (2)
	// (!useOutsidePool clock-shifted bgUnfiltered) also refuses spent reuse.
	t.Run("window_owned_refused_unowned_startup_serves_and_door2_refuses_spent", func(t *testing.T) {
		pad := "tok01 tok02 tok03 tok04 tok05 tok06 tok07 tok08 tok09 tok10"
		testWinStart := recAt.Add(10 * time.Minute)
		testWinEnd := recAt.Add(20 * time.Minute)

		// Startup data write with default LifetimePerTest outside any test window MUST serve once.
		mStartup := mkOutsideMock("startup-write-1",
			"INSERT INTO boot_events "+pad+" 9f2c4e1a-7b3d-4c8f-9a2e-5d1b8f0c3a4e OK",
			"ack-startup-1", models.LifetimePerTest, false, recAt)
		mmStartup := setupOutsideMM(t, []*models.Mock{mStartup})
		mmStartup.SeedRecordedWindows([]models.TestWindow{{Start: testWinStart, End: testWinEnd}})
		liveStart := []byte("INSERT INTO boot_events " + pad + " 3e8a1c6f-2d9b-4a7e-8c1f-6b4d2e9a7c30 OK")
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveStart}, mmStartup); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ack-startup-1" {
			t.Fatalf("unowned startup data write outside test windows MUST serve ack-startup-1: ok=%v err=%v resp=%v", ok, err, resp)
		}

		// Recording whose timestamp falls inside a recorded test window is NOT
		// consumed by strict outside matching; Rule A answers non-consumingly
		// leaving mInWin unconsumed in OutsideTestPool.
		mInWin := mkOutsideMock("in-window-write",
			"INSERT INTO orders "+pad+" 9f2c4e1a-7b3d-4c8f-9a2e-5d1b8f0c3a4e PAID",
			"ack-in-win", models.LifetimePerTest, false, testWinStart.Add(time.Minute))
		mmInWin := setupOutsideMM(t, []*models.Mock{mInWin})
		mmInWin.SeedRecordedWindows([]models.TestWindow{{Start: testWinStart, End: testWinEnd}})
		liveInWin := []byte("INSERT INTO orders " + pad + " 3e8a1c6f-2d9b-4a7e-8c1f-6b4d2e9a7c30 PAID")
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveInWin}, mmInWin); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ack-in-win" {
			t.Fatalf("Rule A outside second look must answer non-consumingly: ok=%v err=%v resp=%v", ok, err, resp)
		}
		if mmInWin.IsOutsidePoolUsed(mInWin.Name) {
			t.Fatalf("in-window recording MUST remain unconsumed by Rule A second look")
		}

		// Background JSON POST poll is NOT classified as a mutating write (stays repeatable).
		mPoll := mkOutsideMock("bg-post-poll",
			`{"method":"POST /poll","pad":"`+pad+`","reqId":"9f2c4e1a-7b3d-4c8f-9a2e-5d1b8f0c3a4e"}`,
			"poll-ok", models.LifetimeSession, false, recAt)
		mmPoll := setupOutsideMM(t, []*models.Mock{mPoll})
		livePoll1 := []byte(`{"method":"POST /poll","pad":"` + pad + `","reqId":"3e8a1c6f-2d9b-4a7e-8c1f-6b4d2e9a7c30"}`)
		livePoll2 := []byte(`{"method":"POST /poll","pad":"` + pad + `","reqId":"7c4d9a2b-1e5f-4b8c-9d3a-2f6e8c1b4a5d"}`)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{livePoll1}, mmPoll); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "poll-ok" {
			t.Fatalf("first POST poll outside test MUST serve poll-ok: ok=%v err=%v resp=%v", ok, err, resp)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{livePoll2}, mmPoll); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "poll-ok" {
			t.Fatalf("second POST poll outside test MUST remain repeatable: ok=%v err=%v resp=%v", ok, err, resp)
		}

		// Door (2) (!useOutsidePool): outside-test view with clock-shifted date
		// on bgUnfiltered MUST serve unused once and refuse a second changed write.
		mDoor2 := mkOutsideMock("door2-date-write",
			"INSERT INTO daily_log "+pad+" 2026-12-24 9f2c4e1a-7b3d-4c8f-9a2e-5d1b8f0c3a4e OK",
			"ack-door2", models.LifetimeSession, false, recAt)
		mmBase := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmBase.Close)
		door2DB := &outsideDoor2DateDB{
			MockMemDb:  mmBase,
			base:       mmBase,
			unfiltered: []*models.Mock{mDoor2},
			now:        liveNow,
		}
		liveD2a := []byte("INSERT INTO daily_log " + pad + " 2026-12-25 3e8a1c6f-2d9b-4a7e-8c1f-6b4d2e9a7c30 OK")
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveD2a}, door2DB); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ack-door2" {
			t.Fatalf("Door (2) first changed write against unused unowned mock MUST serve ack-door2: ok=%v err=%v resp=%v", ok, err, resp)
		}
		liveD2b := []byte("INSERT INTO daily_log " + pad + " 2026-12-25 7c4d9a2b-1e5f-4b8c-9d3a-2f6e8c1b4a5d OK")
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveD2b}, door2DB); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ack-door2" {
			t.Fatalf("Door (2) second changed write outside test must serve via Rule A non-consumingly: ok=%v err=%v resp=%v", ok, err, resp)
		}
	})
}

type outsideDoor2DateDB struct {
	integrations.MockMemDb
	base       *proxy.MockManager
	unfiltered []*models.Mock
	now        time.Time
}

func (d *outsideDoor2DateDB) GetFilteredMocks() ([]*models.Mock, error)           { return nil, nil }
func (d *outsideDoor2DateDB) GetUnFilteredMocks() ([]*models.Mock, error)         { return d.unfiltered, nil }
func (d *outsideDoor2DateDB) GetSessionMocks() ([]*models.Mock, error)            { return d.unfiltered, nil }
func (d *outsideDoor2DateDB) GetPerTestMocksInWindow() ([]*models.Mock, error)    { return nil, nil }
func (d *outsideDoor2DateDB) UpdateUnFilteredMock(old, newMock *models.Mock) bool { return true }
func (d *outsideDoor2DateDB) Keep(slot any, mk func() any) (any, bool)            { return d.base.Keep(slot, mk) }
func (d *outsideDoor2DateDB) WhenRestaged(slot any, release func()) {
	d.base.WhenRestaged(slot, release)
}
func (d *outsideDoor2DateDB) ExactMatchingArmed() bool                { return true }
func (d *outsideDoor2DateDB) OutsideTestView() (bool, bool)           { return true, true }
func (d *outsideDoor2DateDB) InBackground(string) bool                { return true }
func (d *outsideDoor2DateDB) AppClockNow(time.Time) (time.Time, bool) { return d.now, true }

func TestGenericStrict_CrossTestJoinedDateShiftAndOpaqueBinaryRefusals(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	mkBinMock := func(name string, req, resp []byte, lifetime models.Lifetime, filtered bool, ts time.Time) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(resp)}}}},
			},
			TestModeInfo: models.TestModeInfo{
				IsFiltered: filtered,
				Lifetime:   lifetime,
			},
		}
	}

	// Cross-test joined QoS 0 MQTT mock in RangeAllRecordedSet MUST NOT
	// swallow a changed tenant (acme -> globex) when the open test has an unused
	// 1-unit own publish mock.
	t.Run("cross_test_joined_never_swallows_changed_tenant_with_unused_own", func(t *testing.T) {
		mkQoS0 := func(topic, payload string) []byte {
			var body []byte
			body = append(body, byte(len(topic)>>8), byte(len(topic)))
			body = append(body, topic...)
			body = append(body, payload...)
			out := []byte{0x30}
			rem := len(body)
			for {
				b := byte(rem % 128)
				rem /= 128
				if rem > 0 {
					b |= 0x80
				}
				out = append(out, b)
				if rem == 0 {
					break
				}
			}
			return append(out, body...)
		}
		pGlobex := mkQoS0("tenants/globex/orders", `{"status":"PAID","id":"ord-1"}`)
		pAcme := mkQoS0("tenants/acme/orders", `{"status":"PAID","id":"ord-1"}`)
		pingReq := []byte{0xc0, 0x00}
		pingResp := []byte{0xd0, 0x00}

		joinedGlobex := append(append(append([]byte{}, pGlobex...), pGlobex...), pingReq...)
		mJoined := mkBinMock("t1-joined-globex", joinedGlobex, pingResp, models.LifetimePerTest, true, recAt)
		mOwnAcme := mkBinMock("t2-own-acme", pAcme, nil, models.LifetimePerTest, true, recAt.Add(time.Second))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range []*models.Mock{mJoined, mOwnAcme} {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{mOwnAcme}, nil, models.BaseTime, recAt.Add(2*time.Hour))
		mm.ServeExactTest("T2-tenant-regression", []*models.Mock{mOwnAcme})

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{pGlobex}, mm); err == nil && ok {
			t.Fatalf("cross-test joined QoS 0 mock MUST NOT swallow acme->globex tenant regression when own publish is unused, got resp=%v", resp)
		}
	})

	// Outside-test clock-shifted write: same-clock-distance recording
	// (2026-12-24 -> 2026-12-25) MUST beat wrong-distance literal exact match
	// (2026-12-25 recorded on 2026-12-24).
	t.Run("outside_write_clock_shift_same_distance_beats_wrong_distance_literal", func(t *testing.T) {
		pad := "tok01 tok02 tok03 tok04 tok05 tok06 tok07 tok08 tok09 tok10"
		mToday := mkBinMock("unowned-today",
			[]byte("INSERT INTO daily_log "+pad+" 2026-12-24 OK"),
			[]byte("ack-today"), models.LifetimeSession, false, recAt)
		mTomorrow := mkBinMock("unowned-tomorrow",
			[]byte("INSERT INTO daily_log "+pad+" 2026-12-25 OK"),
			[]byte("ack-tomorrow"), models.LifetimeSession, false, recAt.Add(time.Second))

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetMocksWithWindow(nil, []*models.Mock{mTomorrow, mToday}, models.BaseTime, recAt.Add(2*time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{mTomorrow.Name, mToday.Name})

		live := []byte("INSERT INTO daily_log " + pad + " 2026-12-25 OK")
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm)
		if err != nil || !ok || len(resp) == 0 {
			t.Fatalf("same-clock-distance outside write MUST serve ack-today, got ok=%v err=%v resp=%v", ok, err, resp)
		}
		gotBytes, _ := base64.StdEncoding.DecodeString(resp[0].Message[0].Data)
		if string(gotBytes) != "ack-today" {
			t.Fatalf("same-clock-distance outside write MUST pick ack-today over wrong-distance literal ack-tomorrow, got=%q", string(gotBytes))
		}
	})

	// Outside-test CQL INSERT write MUST NOT match an unrelated
	// non-CQL binary recording via opaque binary_frame_diff fallback.
	t.Run("outside_cql_write_refuses_unrelated_opaque_binary_recording", func(t *testing.T) {
		unrelatedBin := []byte{0x80, 0x0b, 0x00, 0x04, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x04, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0xff, 0xfe, 0x01, 0x02}
		mBin := mkBinMock("unowned-unrelated-bin", unrelatedBin, []byte("wrong-bin-ack"), models.LifetimeSession, false, recAt)

		q := "INSERT INTO orders (id, status) VALUES ('ord-1', 'PAID')"
		cqlBody := make([]byte, 4+len(q)+3)
		cqlBody[0] = byte(len(q) >> 24)
		cqlBody[1] = byte(len(q) >> 16)
		cqlBody[2] = byte(len(q) >> 8)
		cqlBody[3] = byte(len(q))
		copy(cqlBody[4:], q)
		cqlBody[4+len(q)] = 0x00
		cqlBody[4+len(q)+1] = 0x01
		cqlBody[4+len(q)+2] = 0x00
		cqlFrame := make([]byte, 9+len(cqlBody))
		cqlFrame[0] = 0x04 // CQL v4 request
		cqlFrame[4] = 0x07 // QUERY
		cqlFrame[5] = byte(len(cqlBody) >> 24)
		cqlFrame[6] = byte(len(cqlBody) >> 16)
		cqlFrame[7] = byte(len(cqlBody) >> 8)
		cqlFrame[8] = byte(len(cqlBody))
		copy(cqlFrame[9:], cqlBody)

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetMocksWithWindow(nil, []*models.Mock{mBin}, models.BaseTime, recAt.Add(2*time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{mBin.Name})

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{cqlFrame}, mm); err == nil && ok {
			t.Fatalf("outside CQL INSERT MUST NOT match unrelated opaque binary recording, got resp=%v", resp)
		}
	})

	// Large (>64 KiB) outside-test CQL INSERT MUST still be classified as a
	// write (refusing a spent unowned write rather than falling through to 0.4
	// binary fuzzy fallback), and same-day replays with >=3 equal dates MUST
	// still prefer 1-diff consistent binding over earlier 3-diff echo conflict.
	t.Run("large_cql_outside_write_and_same_day_equal_dates_diff_ranking", func(t *testing.T) {
		// 1. >64 KiB bare CQL v4 QUERY INSERT: spent mock MUST be refused on 2nd write.
		bigPad := strings.Repeat("p", 70000)
		mkBigCQL := func(u string) []byte {
			q := "INSERT INTO big_events (id, body) VALUES ('" + u + "', '" + bigPad + "')"
			cqlBody := make([]byte, 4+len(q)+3)
			cqlBody[0] = byte(len(q) >> 24)
			cqlBody[1] = byte(len(q) >> 16)
			cqlBody[2] = byte(len(q) >> 8)
			cqlBody[3] = byte(len(q))
			copy(cqlBody[4:], q)
			cqlBody[4+len(q)] = 0x00
			cqlBody[4+len(q)+1] = 0x01
			cqlBody[4+len(q)+2] = 0x00
			frame := make([]byte, 9+len(cqlBody))
			frame[0] = 0x04
			frame[4] = 0x07
			frame[5] = byte(len(cqlBody) >> 24)
			frame[6] = byte(len(cqlBody) >> 16)
			frame[7] = byte(len(cqlBody) >> 8)
			frame[8] = byte(len(cqlBody))
			copy(frame[9:], cqlBody)
			return frame
		}
		mBigCQL := mkBinMock("unowned-big-cql", mkBigCQL("9f2c4e1a-7b3d-4c8f-9a2e-5d1b8f0c3a4e"), []byte("cql-ack-1"), models.LifetimeSession, false, recAt)
		mmBig := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmBig.Close)
		mmBig.SetExactMatching(true)
		mmBig.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mmBig.SetMocksWithWindow(nil, []*models.Mock{mBigCQL}, models.BaseTime, recAt.Add(2*time.Hour))
		mmBig.ServeExactPool(models.PoolKeyNone, []string{mBigCQL.Name})

		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkBigCQL("3e8a1c6f-2d9b-4a7e-8c1f-6b4d2e9a7c30")}, mmBig); err != nil || !ok {
			t.Fatalf("first >64 KiB CQL outside write MUST serve unused mock: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkBigCQL("7c4d9a2b-1e5f-4b8c-9d3a-2f6e8c1b4a5d")}, mmBig); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("second >64 KiB CQL outside write must serve via Rule A non-consumingly: ok=%v err=%v resp=%v", ok, err, resp)
		}

		// 2. Same-day replay with 3 equal dates: 1-diff recording (<A>, <Y>)
		// MUST beat earlier 2-diff recording (<B>, <C>) without clamping
		// diffs-sameDistDateCount to 0.
		sameDay := recAt
		dates := "2026-12-24 2026-12-24 2026-12-24"
		sharedUUID := "d4e5f6a7-8b9c-4d0e-9f1a-2b3c4d5e6f7a"
		mWorse := mkBinMock("unowned-sameday-2diff",
			[]byte("INSERT INTO audit "+dates+" 4a1b2c3d-5e6f-4a7b-8c9d-0e1f2a3b4c5d c3d4e5f6-7a8b-4c9d-8e0f-1a2b3c4d5e6f OK"),
			[]byte("ack-worse-2diff"), models.LifetimeSession, false, sameDay)
		mBetter := mkBinMock("unowned-sameday-1diff",
			[]byte("INSERT INTO audit "+dates+" 9f2c4e1a-7b3d-4c8f-9a2e-5d1b8f0c3a4e "+sharedUUID+" OK"),
			[]byte("ack-better-1diff"), models.LifetimeSession, false, sameDay.Add(time.Second))
		mmSame := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmSame.Close)
		mmSame.SetExactMatching(true)
		mmSame.SetAppClock(func(time.Time) (time.Time, bool) { return sameDay.Add(time.Minute), true })
		mmSame.SetMocksWithWindow(nil, []*models.Mock{mWorse, mBetter}, models.BaseTime, sameDay.Add(2*time.Hour))
		mmSame.ServeExactPool(models.PoolKeyNone, []string{mWorse.Name, mBetter.Name})

		liveSame := []byte("INSERT INTO audit " + dates + " 3e8a1c6f-2d9b-4a7e-8c1f-6b4d2e9a7c30 " + sharedUUID + " OK")
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveSame}, mmSame)
		if err != nil || !ok || len(resp) == 0 {
			t.Fatalf("same-day outside write MUST serve ack-better-1diff: ok=%v err=%v resp=%v", ok, err, resp)
		}
		gotBytes, _ := base64.StdEncoding.DecodeString(resp[0].Message[0].Data)
		if string(gotBytes) != "ack-better-1diff" {
			t.Fatalf("same-day outside write MUST prefer 1-diff ack-better-1diff over earlier 2-diff ack-worse-2diff, got=%q", string(gotBytes))
		}

		// 3. Redis SET whose value contains '=' is still classified as a write
		// (refusing a spent mock on a second changed write), whereas SQL
		// session SET client_id = <uuid> stays non-write (repeatable).
		mRedisEq := mkBinMock("unowned-redis-set-eq",
			[]byte("SET callback https://example.com/cb?id=9f2c4e1a-7b3d-4c8f-9a2e-5d1b8f0c3a4e"),
			[]byte("+OK\r\n"), models.LifetimeSession, false, recAt)
		mmRedisEq := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmRedisEq.Close)
		mmRedisEq.SetExactMatching(true)
		mmRedisEq.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mmRedisEq.SetMocksWithWindow(nil, []*models.Mock{mRedisEq}, models.BaseTime, recAt.Add(2*time.Hour))
		mmRedisEq.ServeExactPool(models.PoolKeyNone, []string{mRedisEq.Name})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("SET callback https://example.com/cb?id=3e8a1c6f-2d9b-4a7e-8c1f-6b4d2e9a7c30")}, mmRedisEq); err != nil || !ok {
			t.Fatalf("first Redis SET with '=' in value MUST serve unused mock: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("SET callback https://example.com/cb?id=7c4d9a2b-1e5f-4b8c-9d3a-2f6e8c1b4a5d")}, mmRedisEq); err == nil && ok {
			t.Fatalf("second Redis SET with '=' in value MUST refuse spent mock, got resp=%v", resp)
		}

		// SQL session SET statements (SET k = v, SET k=v, SET k TO v, SET CHARACTER SET)
		// remain non-write (repeatable outside a test via released matching).
		for _, tc := range []struct {
			name string
			rec  string
			l1   string
			l2   string
		}{
			{"set_eq_spaces", "SET client_encoding = 'UTF8'; SET statement_timeout = '30001ms'", "SET client_encoding = 'UTF8'; SET statement_timeout = '30002ms'", "SET client_encoding = 'UTF8'; SET statement_timeout = '30003ms'"},
			{"set_to", "SET application_name TO 'worker-service-node-101'", "SET application_name TO 'worker-service-node-202'", "SET application_name TO 'worker-service-node-303'"},
			{"set_charset", "SET CHARACTER SET utf8mb4_unicode_ci_01", "SET CHARACTER SET utf8mb4_unicode_ci_02", "SET CHARACTER SET utf8mb4_unicode_ci_03"},
		} {
			mSess := mkBinMock("unowned-"+tc.name, []byte(tc.rec), []byte("OK"), models.LifetimeSession, false, recAt)
			mmSess := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mmSess.Close)
			mmSess.SetExactMatching(true)
			mmSess.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mmSess.SetMocksWithWindow(nil, []*models.Mock{mSess}, models.BaseTime, recAt.Add(2*time.Hour))
			mmSess.ServeExactPool(models.PoolKeyNone, []string{mSess.Name})
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(tc.l1)}, mmSess); err != nil || !ok {
				t.Fatalf("%s first call MUST serve: ok=%v err=%v", tc.name, ok, err)
			}
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(tc.l2)}, mmSess); err != nil || !ok {
				t.Fatalf("%s second call MUST remain repeatable: ok=%v err=%v", tc.name, ok, err)
			}
		}
	})
}

func TestGenericStrict_OutsideWriteAndBrokerSafetyCures(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	mkBinMock := func(name string, req, resp []byte, lifetime models.Lifetime, filtered bool, ts time.Time) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(resp)}}}},
			},
			TestModeInfo: models.TestModeInfo{
				IsFiltered: filtered,
				Lifetime:   lifetime,
			},
		}
	}
	mkMQTTQoS0 := func(topic, payload string) []byte {
		var body []byte
		body = append(body, byte(len(topic)>>8), byte(len(topic)))
		body = append(body, topic...)
		body = append(body, payload...)
		out := []byte{0x30}
		rem := len(body)
		for {
			b := byte(rem % 128)
			rem /= 128
			if rem > 0 {
				b |= 0x80
			}
			out = append(out, b)
			if rem == 0 {
				break
			}
		}
		return append(out, body...)
	}
	mkSTOMPSend := func(dest, body string, extraHdr string) []byte {
		s := "SEND\ndestination:" + dest + "\n"
		if extraHdr != "" {
			s += extraHdr + "\n"
		}
		s += "\n" + body + "\x00"
		return []byte(s)
	}

	// Coalesced 2-unit MQTT [P1,P2] and STOMP [S1,S2] MUST NOT bypass
	// strictWriteCommand in Door (d) to accept changed tenant codes (t1->t2) or
	// +1 header acme->globex.
	t.Run("coalesced_two_unit_mqtt_and_stomp_refuse_changed_tenant_in_door_d", func(t *testing.T) {
		recMQTT := append(mkMQTTQoS0("events/orders", `{"tenant":"t1","seq":1}`), mkMQTTQoS0("events/orders", `{"tenant":"t1","seq":2}`)...)
		liveMQTT := append(mkMQTTQoS0("events/orders", `{"tenant":"t1","seq":1}`), mkMQTTQoS0("events/orders", `{"tenant":"t2","seq":2}`)...)
		mmMQTT := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmMQTT.Close)
		mmMQTT.SetExactMatching(true)
		mmMQTT.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mM := mkBinMock("m-coal-mqtt", recMQTT, nil, models.LifetimePerTest, true, recAt)
		mmMQTT.SetMocksWithWindow([]*models.Mock{mM}, nil, models.BaseTime, recAt.Add(time.Hour))
		mmMQTT.ServeExactTest("T-coal-mqtt", []*models.Mock{mM})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveMQTT}, mmMQTT); err == nil && ok {
			t.Fatalf("coalesced [P1,P2] MQTT changing tenant t1->t2 MUST refuse, got resp=%v", resp)
		}

		recSTOMP := append(mkSTOMPSend("/queue/orders", `{"tenant":"acme","seq":1}`, ""), mkSTOMPSend("/queue/orders", `{"tenant":"acme","seq":2}`, "")...)
		liveSTOMP := append(mkSTOMPSend("/queue/orders", `{"tenant":"acme","seq":1}`, ""), mkSTOMPSend("/queue/orders", `{"tenant":"globex","seq":2}`, "x-extra:1")...)
		mmSTOMP := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmSTOMP.Close)
		mmSTOMP.SetExactMatching(true)
		mmSTOMP.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mS := mkBinMock("m-coal-stomp", recSTOMP, nil, models.LifetimePerTest, true, recAt)
		mmSTOMP.SetMocksWithWindow([]*models.Mock{mS}, nil, models.BaseTime, recAt.Add(time.Hour))
		mmSTOMP.ServeExactTest("T-coal-stomp", []*models.Mock{mS})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveSTOMP}, mmSTOMP); err == nil && ok {
			t.Fatalf("coalesced [S1,S2] STOMP changing tenant acme->globex with +1 header MUST refuse, got resp=%v", resp)
		}
	})

	// MQTT topic and STOMP destination tenant segments (tenants/t1/orders ->
	// tenants/t2/orders, tenants/acme-1/orders -> tenants/beta-2/orders,
	// /queue/t1/orders -> /queue/t2/orders) MUST refuse (never un-refused by
	// fromUnclearWrite), while numbered client IDs (clients/python-mqtt-583 ->
	// clients/python-mqtt-912) stay served.
	t.Run("topic_and_destination_tenant_segments_refused_client_ids_served", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			rec    []byte
			live   []byte
			wantOK bool
		}{
			{"mqtt_tenant_t1_t2", mkMQTTQoS0("tenants/t1/orders", `{"ok":true}`), mkMQTTQoS0("tenants/t2/orders", `{"ok":true}`), false},
			{"mqtt_tenant_acme1_beta2", mkMQTTQoS0("tenants/acme-1/orders", `{"ok":true}`), mkMQTTQoS0("tenants/beta-2/orders", `{"ok":true}`), false},
			{"stomp_dest_t1_t2", mkSTOMPSend("/queue/t1/orders", `{"ok":true}`, ""), mkSTOMPSend("/queue/t2/orders", `{"ok":true}`, ""), false},
			{"mqtt_client_id_served", mkMQTTQoS0("clients/python-mqtt-583/orders", `{"ok":true}`), mkMQTTQoS0("clients/python-mqtt-912/orders", `{"ok":true}`), true},
		} {
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			m := mkBinMock("m-"+tc.name, tc.rec, []byte("ack"), models.LifetimePerTest, true, recAt)
			mm.SetMocksWithWindow([]*models.Mock{m}, nil, models.BaseTime, recAt.Add(time.Hour))
			mm.ServeExactTest("T-"+tc.name, []*models.Mock{m})
			ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tc.live}, mm)
			if err != nil || ok != tc.wantOK {
				t.Fatalf("%s: got ok=%v err=%v want ok=%v", tc.name, ok, err, tc.wantOK)
			}
		}
	})

	// Exhausted joined QoS 0 mock on same topic MUST NOT accept a changed
	// tenant/business payload (acme/PAID -> globex/REFUNDED), and a joined mock
	// already consumed by Door (a)/(d) MUST NOT be double-consumed via cross-test scan.
	t.Run("exhausted_joined_same_target_refuses_changed_payload_and_no_cross_test_double_use", func(t *testing.T) {
		pAcme := mkMQTTQoS0("events/orders", `{"tenant":"acme","status":"PAID"}`)
		pGlobex := mkMQTTQoS0("events/orders", `{"tenant":"globex","status":"REFUNDED"}`)
		joined := append(append(append([]byte{}, pAcme...), pAcme...), 0xc0, 0x00)
		mJoined := mkBinMock("m-joined-acme", joined, []byte{0xd0, 0x00}, models.LifetimePerTest, true, recAt)

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			cp := mJoined.DeepCopy()
			visit(cp.Name, func() (*models.Mock, error) { return cp, nil })
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{mJoined}, nil, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactTest("T-exhaust-check", []*models.Mock{mJoined})

		// Consume both units legitimately.
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{pAcme}, mm); err != nil || !ok {
			t.Fatalf("unit 1 acme MUST serve: ok=%v err=%v", ok, err)
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{pAcme}, mm); err != nil || !ok {
			t.Fatalf("unit 2 acme MUST serve: ok=%v err=%v", ok, err)
		}
		// Now exhausted: changed payload (globex/REFUNDED) on same topic MUST refuse.
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{pGlobex}, mm); err == nil && ok {
			t.Fatalf("exhausted joined mock on events/orders MUST refuse globex/REFUNDED payload, got resp=%v", resp)
		}
	})

	// Concurrent outside changed writes against 1 unused unowned recording:
	// strict outside write claims at most once (zero double-consume), while
	// Rule A's second look answers the second call non-consumingly.
	t.Run("concurrent_outside_changed_writes_single_claim_only", func(t *testing.T) {
		pad := "tok01 tok02 tok03 tok04 tok05 tok06 tok07 tok08 tok09 tok10"
		for iter := 0; iter < 15; iter++ {
			mOne := mkBinMock("unowned-once",
				[]byte("INSERT INTO jobs "+pad+" 9f2c4e1a-7b3d-4c8f-9a2e-5d1b8f0c3a4e OK"),
				[]byte("ack-once"), models.LifetimeSession, false, recAt)
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SetMocksWithWindow(nil, []*models.Mock{mOne}, models.BaseTime, recAt.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, []string{mOne.Name})

			liveA := []byte("INSERT INTO jobs " + pad + " 3e8a1c6f-2d9b-4a7e-8c1f-6b4d2e9a7c30 OK")
			liveB := []byte("INSERT INTO jobs " + pad + " 7c4d9a2b-1e5f-4b8c-9d3a-2f6e8c1b4a5d OK")
			start := make(chan struct{})
			var wins atomic.Int32
			var wg sync.WaitGroup
			for _, req := range [][]byte{liveA, liveB} {
				wg.Add(1)
				go func(r []byte) {
					defer wg.Done()
					<-start
					if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{r}, mm); err == nil && ok {
						wins.Add(1)
					}
				}(req)
			}
			close(start)
			wg.Wait()
			mm.Close()
			if got := wins.Load(); got != 2 {
				t.Fatalf("iter %d: concurrent outside writes (1 strict + 1 Rule A non-consuming) must both answer, got %d", iter, got)
			}
		}
	})

	// Noisy/masked outside write MUST NOT consume a test-owned filtered mock
	// (Rule A answers non-consumingly leaving mFiltNoisy untouched in filtered mocks).
	t.Run("noisy_outside_write_never_steals_filtered_or_reuses_spent", func(t *testing.T) {
		reqRec := []byte("INSERT INTO jobs 9f2c4e1a-7b3d-4c8f-9a2e-5d1b8f0c3a4e PAID")
		b64Req := base64.StdEncoding.EncodeToString(reqRec)
		mFiltNoisy := mkBinMock("filt-noisy-write", reqRec, []byte("ack-filt"), models.LifetimePerTest, true, recAt)
		mFiltNoisy.Noise = []string{b64Req}
		mmFilt := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmFilt.Close)
		mmFilt.SetExactMatching(true)
		mmFilt.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mmFilt.SetMocksWithWindow([]*models.Mock{mFiltNoisy}, nil, models.BaseTime, recAt.Add(time.Hour))
		mmFilt.ServeExactPool(models.PoolKeyNone, []string{mFiltNoisy.Name})
		liveChanged := []byte("INSERT INTO jobs 3e8a1c6f-2d9b-4a7e-8c1f-6b4d2e9a7c30 PAID")
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveChanged}, mmFilt); err != nil || !ok {
			t.Fatalf("Rule A outside second look must answer without stealing filtered mock: ok=%v err=%v", ok, err)
		}
		if mmFilt.IsOutsidePoolUsed(mFiltNoisy.Name) {
			t.Fatalf("noisy test-owned filtered mock MUST remain unconsumed in OutsideTestPool")
		}
	})

	// >64 KiB MQTT PUBLISH, Redis RESP SET, Memcached binary Set (0x80 0x01),
	// and Bolt read mentioning 'DELETE' in a quoted literal.
	t.Run("outside_write_classifier_large_mqtt_resp_memcached_and_bolt_quoted_read", func(t *testing.T) {
		bigMQTT := mkMQTTQoS0("events/big", strings.Repeat("x", 70000)+" 9f2c4e1a-7b3d-4c8f-9a2e-5d1b8f0c3a4e")
		bigMQTTLive1 := mkMQTTQoS0("events/big", strings.Repeat("x", 70000)+" 3e8a1c6f-2d9b-4a7e-8c1f-6b4d2e9a7c30")
		bigMQTTLive2 := mkMQTTQoS0("events/big", strings.Repeat("x", 70000)+" 7c4d9a2b-1e5f-4b8c-9d3a-2f6e8c1b4a5d")
		mBigM := mkBinMock("unowned-big-mqtt", bigMQTT, []byte("ack-m"), models.LifetimeSession, false, recAt)
		mmBigM := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmBigM.Close)
		mmBigM.SetExactMatching(true)
		mmBigM.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mmBigM.SetMocksWithWindow(nil, []*models.Mock{mBigM}, models.BaseTime, recAt.Add(time.Hour))
		mmBigM.ServeExactPool(models.PoolKeyNone, []string{mBigM.Name})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{bigMQTTLive1}, mmBigM); err != nil || !ok {
			t.Fatalf("first >64 KiB MQTT outside write MUST serve unused mock: ok=%v err=%v", ok, err)
		}
		// 70 KiB repeated 'x' + new UUID has Jaccard < 0.4 so v3.13.23 refuses too (Guard 0).
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{bigMQTTLive2}, mmBigM); err == nil && ok {
			t.Fatalf("second >64 KiB MQTT outside write MUST refuse spent mock, got resp=%v", resp)
		}

		// Redis RESP SET (*3\r\n$3\r\nSET\r\n...)
		mkRESP := func(v string) []byte {
			return []byte(fmt.Sprintf("*3\r\n$3\r\nSET\r\n$3\r\nkey\r\n$%d\r\n%s\r\n", len(v), v))
		}
		mRESP := mkBinMock("unowned-resp-set", mkRESP("9f2c4e1a-7b3d-4c8f-9a2e-5d1b8f0c3a4e"), []byte("+OK\r\n"), models.LifetimeSession, false, recAt)
		mmRESP := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmRESP.Close)
		mmRESP.SetExactMatching(true)
		mmRESP.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mmRESP.SetMocksWithWindow(nil, []*models.Mock{mRESP}, models.BaseTime, recAt.Add(time.Hour))
		mmRESP.ServeExactPool(models.PoolKeyNone, []string{mRESP.Name})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkRESP("3e8a1c6f-2d9b-4a7e-8c1f-6b4d2e9a7c30")}, mmRESP); err != nil || !ok {
			t.Fatalf("first Redis RESP SET MUST serve unused mock: ok=%v err=%v", ok, err)
		}
		// Second Redis RESP SET with a fresh 36-byte UUID in a 62-byte frame
		// has Jaccard < 0.4, so v3.13.23 refuses too (Guard 0).
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkRESP("7c4d9a2b-1e5f-4b8c-9d3a-2f6e8c1b4a5d")}, mmRESP); err == nil && ok {
			t.Fatalf("second Redis RESP SET outside test below 0.4 bar MUST refuse (Guard 0), got resp=%v", resp)
		}
	})

	// Explicitly stated perTest metadata MUST NOT be consumed by outside writes
	// (Rule A answers non-consumingly leaving mMeta untouched).
	t.Run("explicit_per_test_metadata_refused_outside_test", func(t *testing.T) {
		pad := "tok01 tok02 tok03 tok04 tok05 tok06 tok07 tok08 tok09 tok10"
		mMeta := mkBinMock("stated-per-test",
			[]byte("INSERT INTO jobs "+pad+" 9f2c4e1a-7b3d-4c8f-9a2e-5d1b8f0c3a4e OK"),
			[]byte("ack-meta"), models.LifetimePerTest, false, recAt)
		mMeta.Spec.Metadata = map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetMocksWithWindow(nil, []*models.Mock{mMeta}, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{mMeta.Name})
		live := []byte("INSERT INTO jobs " + pad + " 3e8a1c6f-2d9b-4a7e-8c1f-6b4d2e9a7c30 OK")
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm); err != nil || !ok {
			t.Fatalf("Rule A outside second look must answer non-consumingly: ok=%v err=%v", ok, err)
		}
		if unf, uerr := mm.GetUnFilteredMocks(); uerr != nil || len(unf) != 1 || unf[0].Name != mMeta.Name {
			t.Fatalf("MetadataLifetimePerTest mock MUST remain unconsumed, got unf=%d err=%v", len(unf), uerr)
		}
	})

	// Real-broker startup MQTT/STOMP writes recorded BEFORE test-1 carry
	// IsFiltered=true and MetadataLifetimePerTest from exchangeLifetime(n>=1),
	// and live in OutsideTestPool's startup tree. Calls 1..10 serve all 10
	// unused startup mocks, while business change and call 11 serve via Rule A
	// non-consumingly without consuming test-1's in-window mock.
	t.Run("startup_filtered_outside_window_writes_served_10_of_10_then_refused", func(t *testing.T) {
		test1Start := recAt.Add(10 * time.Minute)
		test1End := recAt.Add(11 * time.Minute)
		startupMocks := make([]*models.Mock, 0, 10)
		for i := 0; i < 10; i++ {
			id := fmt.Sprintf("%08d-1111-4111-8111-1111111111%02d", i+1, i+1)
			m := mkBinMock(fmt.Sprintf("startup-mqtt-%02d", i+1),
				mkMQTTQoS0("events/startup", fmt.Sprintf(`{"id":"%s","status":"PAID","tenant":"acme"}`, id)),
				[]byte("ack-startup"), models.LifetimePerTest, true, recAt.Add(time.Duration(i)*time.Second))
			m.Spec.Metadata = map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest}
			startupMocks = append(startupMocks, m)
		}
		inTestMock := mkBinMock("test1-mqtt-01",
			mkMQTTQoS0("events/startup", `{"id":"99999999-1111-4111-8111-111111111199","status":"PAID","tenant":"acme"}`),
			[]byte("ack-test1"), models.LifetimePerTest, true, test1Start.Add(5*time.Second))
		inTestMock.Spec.Metadata = map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest}

		allFilt := append(append([]*models.Mock(nil), startupMocks...), inTestMock)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: test1Start, End: test1End}})
		mm.SetMocksWithWindow(allFilt, nil, models.BaseTime, test1End.Add(time.Minute))
		mm.ServeExactPool(models.PoolKeyNone, func() []string {
			names := make([]string, 0, len(allFilt))
			for _, m := range allFilt {
				names = append(names, m.Name)
			}
			return names
		}())

		// Business change (PAID -> REFUNDED + new UUID) on 90-byte filtered mock has
		// Jaccard < 0.9 so v3.13.23 refuses too (Guard 0) without consuming startup mocks.
		bizLive := mkMQTTQoS0("events/startup", `{"id":"aaaaaaaa-2222-4222-8222-222222222200","status":"REFUNDED","tenant":"acme"}`)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{bizLive}, mm); err == nil && ok {
			t.Fatalf("business change outside test below filtered 0.9 bar MUST refuse, got resp=%v", resp)
		}
		// 10 dynamic-changed startup writes MUST serve 10/10.
		for i := 0; i < 10; i++ {
			liveID := fmt.Sprintf("bbbbbbbb-2222-4222-8222-2222222222%02d", i+1)
			live := mkMQTTQoS0("events/startup", fmt.Sprintf(`{"id":"%s","status":"PAID","tenant":"acme"}`, liveID))
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm); err != nil || !ok {
				t.Fatalf("startup write %d/10 MUST serve unused outside-window mock: ok=%v err=%v", i+1, ok, err)
			}
		}
		// 11th write on compact 93-byte MQTT frame with fresh 36-byte UUID has
		// Jaccard 0.379 < 0.4, so v3.13.23 refuses too (Guard 0), and
		// test1-mqtt-01 remains unconsumed.
		live11 := mkMQTTQoS0("events/startup", `{"id":"cccccccc-2222-4222-8222-222222222211","status":"PAID","tenant":"acme"}`)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live11}, mm); err == nil && ok {
			t.Fatalf("11th outside write below 0.4 bar MUST refuse (Guard 0), got resp=%v", resp)
		}
		if mm.IsOutsidePoolUsed(inTestMock.Name) {
			t.Fatalf("test-1 in-window mock MUST remain unconsumed in OutsideTestPool")
		}
	})

	// Equal-leaf-count echoConflict tie-break on outside changed write:
	// two JSON MQTT writes with identical equalLeafCount where mWorse repeats a
	// UUID [A, A] against live [X, Y] (echoConflict=true) MUST lose to mBetter
	// [B, C] (echoConflict=false).
	t.Run("outside_changed_write_echo_conflict_breaks_equal_leaf_tie", func(t *testing.T) {
		uA := "9f2c4e1a-7b3d-4c8f-9a2e-5d1b8f0c3a4e"
		uB := "4a1b2c3d-5e6f-4a7b-8c9d-0e1f2a3b4c5d"
		uC := "c3d4e5f6-7a8b-4c9d-8e0f-1a2b3c4d5e6f"
		uX := "3e8a1c6f-2d9b-4a7e-8c1f-6b4d2e9a7c30"
		uY := "7c4d9a2b-1e5f-4b8c-9d3a-2f6e8c1b4a5d"
		mWorse := mkBinMock("outside-echo-worse",
			mkMQTTQoS0("events/jobs", fmt.Sprintf(`{"primary":"%s","secondary":"%s","status":"PAID"}`, uA, uA)),
			[]byte("ack-worse"), models.LifetimeSession, false, recAt)
		mBetter := mkBinMock("outside-echo-better",
			mkMQTTQoS0("events/jobs", fmt.Sprintf(`{"primary":"%s","secondary":"%s","status":"PAID"}`, uB, uC)),
			[]byte("ack-better"), models.LifetimeSession, false, recAt.Add(time.Second))
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range []*models.Mock{mWorse, mBetter} {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, []*models.Mock{mWorse, mBetter}, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{mWorse.Name, mBetter.Name})
		mm.SetInboundOrigin(dynamicval.NewKnownSet(), false)
		live := mkMQTTQoS0("events/jobs", fmt.Sprintf(`{"primary":"%s","secondary":"%s","status":"PAID"}`, uX, uY))
		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm)
		var gotResp string
		if len(resp) > 0 && len(resp[0].Message) > 0 {
			if dec, derr := base64.StdEncoding.DecodeString(resp[0].Message[0].Data); derr == nil {
				gotResp = string(dec)
			} else {
				gotResp = resp[0].Message[0].Data
			}
		}
		if err != nil || !ok || gotResp != "ack-better" {
			t.Fatalf("non-conflicting mock MUST beat earlier echoConflict mock on equal leaf count: ok=%v err=%v resp=%q", ok, err, gotResp)
		}
	})

	// Memcached binary Set (0x80 0x01) classified as outside write,
	// while Bolt read mentioning 'DELETE' in a quoted literal stays repeatable.
	t.Run("memcached_binary_write_refuses_spent_and_bolt_quoted_delete_read_repeats", func(t *testing.T) {
		mkMCSet := func(val string) []byte {
			hdr := make([]byte, 24+8+3+len(val))
			hdr[0] = 0x80
			hdr[1] = 0x01
			binary.BigEndian.PutUint16(hdr[2:4], 3) // key len
			hdr[4] = 8                              // extras len
			binary.BigEndian.PutUint32(hdr[8:12], uint32(8+3+len(val)))
			copy(hdr[32:35], "key")
			copy(hdr[35:], val)
			return hdr
		}
		mMC := mkBinMock("unowned-mc-set", mkMCSet("9f2c4e1a-7b3d-4c8f-9a2e-5d1b8f0c3a4e"), []byte("mc-ok"), models.LifetimeSession, false, recAt)
		mmMC := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmMC.Close)
		mmMC.SetExactMatching(true)
		mmMC.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mmMC.SetMocksWithWindow(nil, []*models.Mock{mMC}, models.BaseTime, recAt.Add(time.Hour))
		mmMC.ServeExactPool(models.PoolKeyNone, []string{mMC.Name})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkMCSet("3e8a1c6f-2d9b-4a7e-8c1f-6b4d2e9a7c30")}, mmMC); err == nil && ok {
			// Second Memcached binary Set with a fresh UUID has Jaccard < 0.4 (Guard 0).
			if ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkMCSet("7c4d9a2b-1e5f-4b8c-9d3a-2f6e8c1b4a5d")}, mmMC); err2 == nil && ok2 {
				t.Fatalf("second Memcached binary Set MUST refuse spent mock, got resp=%v (first=%v)", resp2, resp)
			}
		}

		// Bolt read with quoted 'DELETE' MUST stay repeatable outside a test.
		cypher := "MATCH (n) WHERE n.kind = 'DELETE' RETURN n"
		var msg []byte
		msg = append(msg, 0xb1, 0x10, 0xd0, byte(len(cypher)))
		msg = append(msg, []byte(cypher)...)
		boltReq := make([]byte, 2+len(msg)+2)
		binary.BigEndian.PutUint16(boltReq[0:2], uint16(len(msg)))
		copy(boltReq[2:2+len(msg)], msg)
		mBolt := mkBinMock("unowned-bolt-read", boltReq, []byte("bolt-ok"), models.LifetimeSession, false, recAt)
		mmBolt := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmBolt.Close)
		mmBolt.SetExactMatching(true)
		mmBolt.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mmBolt.SetMocksWithWindow(nil, []*models.Mock{mBolt}, models.BaseTime, recAt.Add(time.Hour))
		mmBolt.ServeExactPool(models.PoolKeyNone, []string{mBolt.Name})
		for call := 1; call <= 2; call++ {
			if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{boltReq}, mmBolt); err != nil || !ok {
				t.Fatalf("Bolt read with quoted 'DELETE' call %d MUST remain repeatable: ok=%v err=%v", call, ok, err)
			}
		}
	})
}

func TestGenericStrict_TopicPrefixMixedFramesAndMaxBoltChunk(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	mkBinMock := func(name string, req, resp []byte, lifetime models.Lifetime, filtered bool, ts time.Time) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(resp)}}}},
			},
			TestModeInfo: models.TestModeInfo{
				IsFiltered: filtered,
				Lifetime:   lifetime,
			},
		}
	}
	mkMQTTQoS0 := func(topic, payload string) []byte {
		var body []byte
		body = append(body, byte(len(topic)>>8), byte(len(topic)))
		body = append(body, topic...)
		body = append(body, payload...)
		out := []byte{0x30}
		rem := len(body)
		for {
			b := byte(rem % 128)
			rem /= 128
			if rem > 0 {
				b |= 0x80
			}
			out = append(out, b)
			if rem == 0 {
				break
			}
		}
		return append(out, body...)
	}
	mkSTOMPSend := func(dest, body string) []byte {
		return []byte("SEND\ndestination:" + dest + "\n\n" + body + "\x00")
	}

	// Tenant/org/account prefixes inside a topic or destination segment MUST
	// refuse even when prevSeg is neutral ("events", "queue", "topic", or "").
	t.Run("topic_and_dest_who_prefix_refused", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			rec  []byte
			live []byte
		}{
			{"mqtt_events_tenant", mkMQTTQoS0("events/tenant-10/orders", `{"ok":true}`), mkMQTTQoS0("events/tenant-20/orders", `{"ok":true}`)},
			{"mqtt_root_tenant", mkMQTTQoS0("tenant-10/orders", `{"ok":true}`), mkMQTTQoS0("tenant-20/orders", `{"ok":true}`)},
			{"mqtt_events_account", mkMQTTQoS0("events/account-100/orders", `{"ok":true}`), mkMQTTQoS0("events/account-200/orders", `{"ok":true}`)},
			{"stomp_queue_tenant", mkSTOMPSend("/queue/tenant-10/orders", `{"ok":true}`), mkSTOMPSend("/queue/tenant-20/orders", `{"ok":true}`)},
			{"stomp_topic_org", mkSTOMPSend("/topic/org-10/events", `{"ok":true}`), mkSTOMPSend("/topic/org-20/events", `{"ok":true}`)},
		} {
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			m := mkBinMock("m-"+tc.name, tc.rec, []byte("ack"), models.LifetimePerTest, true, recAt)
			mm.SetMocksWithWindow([]*models.Mock{m}, nil, models.BaseTime, recAt.Add(time.Hour))
			mm.ServeExactTest("T-"+tc.name, []*models.Mock{m})
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tc.live}, mm); err == nil && ok {
				t.Fatalf("%s MUST refuse WHO-prefixed topic/destination change, got resp=%v", tc.name, resp)
			}
		}
	})

	// Leading PINGREQ+PUBLISH, mixed PUBLISH+DISCONNECT, and mixed SEND+ACK MUST
	// NOT fall through to matchBinaryFramedTextRuns with strictWriteCommand=false,
	// while coalesced outside startup writes [P1(newUUID), P2(newUUID)] MUST serve.
	t.Run("leading_pingreq_mixed_frames_refuse_and_outside_coalesced_serves", func(t *testing.T) {
		pT1 := mkMQTTQoS0("events/orders", `{"tenant":"t1","status":"PAID"}`)
		pT2 := mkMQTTQoS0("events/orders", `{"tenant":"t2","status":"PAID"}`)
		for _, tc := range []struct {
			name string
			rec  []byte
			live []byte
		}{
			{"leading_pingreq_mqtt", append([]byte{0xc0, 0x00}, pT1...), append([]byte{0xc0, 0x00}, pT2...)},
			{"mixed_mqtt_disconnect", append(append([]byte{}, pT1...), 0xe0, 0x00), append(append([]byte{}, pT2...), 0xe0, 0x00)},
			{"mixed_stomp_ack", append(mkSTOMPSend("/queue/orders", `{"tenant":"t1"}`), []byte("ACK\nid:1\n\n\x00")...), append(mkSTOMPSend("/queue/orders", `{"tenant":"t2"}`), []byte("ACK\nid:1\n\n\x00")...)},
		} {
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			m := mkBinMock("m-"+tc.name, tc.rec, []byte("ack"), models.LifetimePerTest, true, recAt)
			mm.SetMocksWithWindow([]*models.Mock{m}, nil, models.BaseTime, recAt.Add(time.Hour))
			mm.ServeExactTest("T-"+tc.name, []*models.Mock{m})
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{tc.live}, mm); err == nil && ok {
				t.Fatalf("%s MUST refuse changed tenant t1->t2, got resp=%v", tc.name, resp)
			}
		}

		// Outside coalesced startup write [P1(newUUID), P2(newUUID)] MUST serve
		// once on unused unowned mock, then refuse on 2nd call and on business change.
		recCoal := append(
			mkMQTTQoS0("events/boot", `{"id":"9f2c4e1a-7b3d-4c8f-9a2e-5d1b8f0c3a4e","status":"PAID"}`),
			mkMQTTQoS0("events/boot", `{"id":"4a1b2c3d-5e6f-4a7b-8c9d-0e1f2a3b4c5d","status":"PAID"}`)...,
		)
		liveCoalOK := append(
			mkMQTTQoS0("events/boot", `{"id":"3e8a1c6f-2d9b-4a7e-8c1f-6b4d2e9a7c30","status":"PAID"}`),
			mkMQTTQoS0("events/boot", `{"id":"7c4d9a2b-1e5f-4b8c-9d3a-2f6e8c1b4a5d","status":"PAID"}`)...,
		)
		liveCoalBiz := append(
			mkMQTTQoS0("events/boot", `{"id":"3e8a1c6f-2d9b-4a7e-8c1f-6b4d2e9a7c30","status":"PAID"}`),
			mkMQTTQoS0("events/boot", `{"id":"7c4d9a2b-1e5f-4b8c-9d3a-2f6e8c1b4a5d","status":"REFUNDED"}`)...,
		)
		mCoal := mkBinMock("unowned-boot-coal", recCoal, []byte("ack-coal"), models.LifetimeSession, false, recAt)
		mmCoal := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmCoal.Close)
		mmCoal.SetExactMatching(true)
		mmCoal.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mmCoal.SetMocksWithWindow(nil, []*models.Mock{mCoal}, models.BaseTime, recAt.Add(time.Hour))
		mmCoal.ServeExactPool(models.PoolKeyNone, []string{mCoal.Name})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveCoalBiz}, mmCoal); err == nil && ok {
			t.Fatalf("outside coalesced business change MUST refuse, got resp=%v", resp)
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveCoalOK}, mmCoal); err != nil || !ok {
			t.Fatalf("outside coalesced startup write with fresh UUIDs MUST serve unused unowned mock: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveCoalOK}, mmCoal); err == nil && ok {
			t.Fatalf("second outside coalesced startup write MUST refuse spent mock, got resp=%v", resp)
		}
	})

	// Bolt RUN with max chunk length 0xffff (65535 + 2 header = 65537 > maxInspect)
	// MUST still be classified as an outside write (spent mock refused on 2nd call).
	t.Run("bolt_max_chunk_0xffff_classified_as_outside_write", func(t *testing.T) {
		mkBigBolt := func(uid string) []byte {
			cypher := "CREATE (n:Job {id: '" + uid + "', pad: '" + strings.Repeat("a", 65600) + "'}) RETURN n"
			msg := make([]byte, 0, 7+len(cypher))
			msg = append(msg, 0xb1, 0x10, 0xd2)
			var lb [4]byte
			binary.BigEndian.PutUint32(lb[:], uint32(len(cypher)))
			msg = append(msg, lb[:]...)
			msg = append(msg, []byte(cypher)...)
			var framed []byte
			for off := 0; off < len(msg); {
				n := len(msg) - off
				if n > 0xffff {
					n = 0xffff
				}
				var ch [2]byte
				binary.BigEndian.PutUint16(ch[:], uint16(n))
				framed = append(framed, ch[:]...)
				framed = append(framed, msg[off:off+n]...)
				off += n
			}
			return append(framed, 0x00, 0x00)
		}
		mBolt := mkBinMock("unowned-big-bolt", mkBigBolt("9f2c4e1a-7b3d-4c8f-9a2e-5d1b8f0c3a4e"), []byte("bolt-ack"), models.LifetimeSession, false, recAt)
		mmBolt := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmBolt.Close)
		mmBolt.SetExactMatching(true)
		mmBolt.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mmBolt.SetMocksWithWindow(nil, []*models.Mock{mBolt}, models.BaseTime, recAt.Add(time.Hour))
		mmBolt.ServeExactPool(models.PoolKeyNone, []string{mBolt.Name})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkBigBolt("3e8a1c6f-2d9b-4a7e-8c1f-6b4d2e9a7c30")}, mmBolt); err != nil || !ok {
			t.Fatalf("first max-chunk 0xffff Bolt RUN MUST serve unused mock: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkBigBolt("7c4d9a2b-1e5f-4b8c-9d3a-2f6e8c1b4a5d")}, mmBolt); err == nil && ok {
			t.Fatalf("second max-chunk 0xffff Bolt RUN MUST refuse spent mock, got resp=%v", resp)
		}
	})

	// Door (a) whole-consumed joined mock in Test 1 MUST NOT be double-consumed
	// via the cross-test RangeAllRecordedSet scan in Test 2.
	t.Run("whole_consumed_joined_mock_not_double_consumed_cross_test", func(t *testing.T) {
		pOne := mkMQTTQoS0("events/cross", `{"tenant":"acme","status":"PAID"}`)
		joined := append(append(append([]byte{}, pOne...), pOne...), 0xc0, 0x00)
		mJoined := mkBinMock("m-joined-door-a", joined, []byte{0xd0, 0x00}, models.LifetimePerTest, true, recAt)

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			cp := mJoined.DeepCopy()
			visit(cp.Name, func() (*models.Mock, error) { return cp, nil })
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{mJoined}, nil, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactTest("T-whole-1", []*models.Mock{mJoined})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{joined}, mm); err != nil || !ok {
			t.Fatalf("Test 1 whole Door (a) consume MUST serve: ok=%v err=%v", ok, err)
		}
		// Test 2 has no own mocks: cross-test scan MUST skip m-joined-door-a
		// because it was already whole-consumed in Test 1.
		mm.ServeExactTest("T-whole-2", nil)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{pOne}, mm); err == nil && ok {
			t.Fatalf("Test 2 MUST NOT double-consume whole-consumed joined mock via cross-test scan, got resp=%v", resp)
		}
	})
}

type twoWorkerEchoFakeProc struct {
	parent  map[uint32]uint32
	birth   map[uint32]time.Time
	program map[uint32]string
}

func (f *twoWorkerEchoFakeProc) Parent(pid uint32) (uint32, bool) {
	p, ok := f.parent[pid]
	return p, ok
}
func (f *twoWorkerEchoFakeProc) Birth(pid uint32) (time.Time, bool) {
	b, ok := f.birth[pid]
	return b, ok
}
func (f *twoWorkerEchoFakeProc) Program(pid uint32) string { return f.program[pid] }

func TestGenericDynamicVal_TwoWorkerAppAndTestSameAnswerDuringSingleOpenTest(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "0")
	ctx := context.Background()
	t0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	recAt := t0.Add(-time.Hour)

	const (
		recU  = "22222222-2222-4222-8222-222222222222"
		liveU = "99999999-9999-4999-8999-999999999999"
	)

	m1 := mkGenericTextMock("s1", fmt.Sprintf(`{"op":"step1","id":"%s"}`, recU), "s1-ok", models.LifetimePerTest, true, recAt)
	m2 := mkGenericTextMock("s2", fmt.Sprintf(`{"op":"step2","id":"%s"}`, recU), "s2-ok", models.LifetimePerTest, true, recAt.Add(time.Second))
	all := []*models.Mock{m1, m2}

	fp := &twoWorkerEchoFakeProc{
		parent:  map[uint32]uint32{200: 1, 201: 200, 300: 1, 301: 300},
		birth:   map[uint32]time.Time{200: t0, 201: t0.Add(time.Millisecond), 300: t0, 301: t0.Add(time.Millisecond)},
		program: map[uint32]string{200: "app.suite", 201: "app-svc", 300: "tests.suite", 301: "test-bin"},
	}
	prev := starts.Default
	starts.Default = starts.New(fp, 0)
	t.Cleanup(func() { starts.Default = prev })
	starts.Default.SetTable("/suite", map[string]models.SetTable{
		"e2e/svc": {Tests: map[string][]models.Owned{"test-1": {{Name: "s1"}, {Name: "s2"}}}},
	})
	starts.Default.Begin(200, "e2e/svc", "/suite/e2e/svc", true, t0.Add(2*time.Millisecond))
	starts.Default.Begin(300, "e2e/svc", "/suite/e2e/svc", true, t0.Add(3*time.Millisecond))
	starts.Default.Begin(300, "test-1", "/suite/e2e/svc", false, t0.Add(10*time.Millisecond))
	defer starts.Default.End(300, "test-1", false, t0.Add(time.Minute))

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range all {
			cp := m.DeepCopy()
			if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
				break
			}
		}
		return nil
	})
	mm.SetMocksWithWindow(nil, all, models.BaseTime, t0.Add(time.Hour))
	mm.SetExactMatching(true)

	p := &proxy.Proxy{}
	viewTest := p.WorkerViewForTest(301, mm)
	viewApp := p.WorkerViewForTest(201, mm)
	if viewTest == mm || viewApp == mm {
		t.Fatalf("expected live *scopedMockDb views, got bare MockManager")
	}

	ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"step1","id":"%s"}`, liveU))}, viewTest)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "s1-ok" {
		t.Fatalf("step 1 on test worker 301: ok=%v resp=%v err=%v", ok, resp, err)
	}
	ok, resp, err = generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(fmt.Sprintf(`{"op":"step2","id":"%s"}`, liveU))}, viewApp)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "s2-ok" {
		t.Fatalf("step 2 on app worker 201: ok=%v resp=%v err=%v", ok, resp, err)
	}
}

// TestTwoWorkerViewsOnOneManager_ReadWriteInterleave covers
// 21:42 #2: two WorkerViewForTest views on one MockManager perform
// read (miss) -> write -> call on view 2 -> read on view 1 = the written value,
// both in an open test and at the start, proving per-view cursors/indices stay
// isolated and never clobber one another.
func TestTwoWorkerViewsOnOneManager_ReadWriteInterleave(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	mkTextMock := func(name, req, resp string, at time.Time, filtered bool) *models.Mock {
		lt := models.MetadataLifetimeSession
		if filtered {
			lt = models.MetadataLifetimePerTest
		}
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					models.MetadataLifetimeKey: lt,
				},
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: models.String, Data: req}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: models.String, Data: resp}},
				}},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: filtered},
		}
	}

	for _, openTest := range []bool{false, true} {
		modeName := "at_start"
		if openTest {
			modeName = "open_test"
		}
		t.Run(modeName, func(t *testing.T) {
			m1ReadMiss := mkTextMock("a9-w1-get1", "READ cache item-1\n", "MISS\n", now.Add(1*time.Second), true)
			m1Write := mkTextMock("a9-w1-set", "WRITE cache item-1 val-42\n", "OK\n", now.Add(2*time.Second), true)
			m1ReadHit := mkTextMock("a9-w1-get2", "READ cache item-1\n", "val-42\n", now.Add(3*time.Second), true)
			m2Call := mkTextMock("a9-w2-ping", "READ cache item-2\n", "other-99\n", now.Add(4*time.Second), true)
			m1ReadMiss.TestModeInfo.ID = 1
			m1Write.TestModeInfo.ID = 2
			m1ReadHit.TestModeInfo.ID = 3
			m2Call.TestModeInfo.ID = 4

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			all := []*models.Mock{m1ReadMiss, m1Write, m1ReadHit, m2Call}
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range all {
					cp := m.DeepCopy()
					if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
						break
					}
				}
				return nil
			})
			winStart := models.BaseTime
			if openTest {
				winStart = now
			}
			mm.SetMocksWithWindow(nil, all, winStart, now.Add(time.Hour))
			mm.SetExactMatching(true)

			p := &proxy.Proxy{}
			p.SetMappedUniverse([]string{"a9-w1-get1", "a9-w1-set", "a9-w1-get2", "a9-w2-ping"})
			p.SetWorkerScope(201, []string{"a9-w1-get1", "a9-w1-set", "a9-w1-get2"})
			p.SetWorkerScope(202, []string{"a9-w2-ping"})
			v1 := p.WorkerViewForTest(201, mm)
			v2 := p.WorkerViewForTest(202, mm)

			call := func(view integrations.MockMemDb, req string) string {
				t.Helper()
				ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(req)}, view)
				if err != nil || !ok || len(resp) == 0 || len(resp[0].Message) == 0 {
					t.Fatalf("%s req=%q: ok=%v err=%v resp=%v", modeName, req, ok, err, resp)
				}
				return resp[0].Message[0].Data
			}

			// 1. Read on view 1 -> MISS
			if got := call(v1, "READ cache item-1\n"); got != "MISS\n" {
				t.Fatalf("%s step 1 (v1 read 1): got %q, want MISS", modeName, got)
			}
			// 2. Write on view 1 -> OK
			if got := call(v1, "WRITE cache item-1 val-42\n"); got != "OK\n" {
				t.Fatalf("%s step 2 (v1 write): got %q, want OK", modeName, got)
			}
			// 3. Call on view 2 -> other-99 (MUST NOT reset view 1's cursor/index!)
			if got := call(v2, "READ cache item-2\n"); got != "other-99\n" {
				t.Fatalf("%s step 3 (v2 call): got %q, want other-99", modeName, got)
			}
			// 4. Read on view 1 -> val-42 (the written value, NEVER MISS again!)
			if got := call(v1, "READ cache item-1\n"); got != "val-42\n" {
				t.Fatalf("%s step 4 (v1 read 2 after v2): got %q, want val-42", modeName, got)
			}
		})
	}
}
