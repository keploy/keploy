package generic

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type exactGenericTestDB struct {
	integrations.MockMemDb
	mu      sync.Mutex
	own     []*models.Mock
	bg      []*models.Mock
	serving bool
}

func newExactGenericMockDB(own, bg []*models.Mock) *exactGenericTestDB {
	return &exactGenericTestDB{
		own:     append([]*models.Mock(nil), own...),
		bg:      append([]*models.Mock(nil), bg...),
		serving: true,
	}
}

var _ integrations.MockMemDb = (*exactGenericTestDB)(nil)

func (d *exactGenericTestDB) GetFilteredMocks() ([]*models.Mock, error) {
	return nil, nil
}
func (d *exactGenericTestDB) GetUnFilteredMocks() ([]*models.Mock, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]*models.Mock, 0, len(d.own)+len(d.bg))
	out = append(out, d.own...)
	out = append(out, d.bg...)
	return out, nil
}
func (d *exactGenericTestDB) UpdateUnFilteredMock(old *models.Mock, newMock *models.Mock) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i, m := range d.own {
		if m == old {
			d.own = append(d.own[:i], d.own[i+1:]...)
			return true
		}
	}
	for i, m := range d.bg {
		if m == old {
			d.bg[i] = newMock
			return true
		}
	}
	return false
}
func (d *exactGenericTestDB) GetMySQLCounts() (int, int, int) { return 0, 0, 0 }
func (d *exactGenericTestDB) ExactServing() bool              { return d.serving }
func (d *exactGenericTestDB) ExactMatching() bool             { return d.serving }
func (d *exactGenericTestDB) ExactMatchingArmed() bool        { return d.serving }
func (d *exactGenericTestDB) InOpenTest() bool                { return d.serving }
func (d *exactGenericTestDB) IsOutsideEveryTestRecording(m *models.Mock) bool {
	return d.InBackground(m)
}
func (d *exactGenericTestDB) StagingGeneration() uint64 { return 1 }
func (d *exactGenericTestDB) InBackground(m *models.Mock) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, b := range d.bg {
		if b == m {
			return true
		}
	}
	return false
}
func (d *exactGenericTestDB) GetSessionMocks() ([]*models.Mock, error) {
	return d.GetUnFilteredMocks()
}
func (d *exactGenericTestDB) GetAllMocks() ([]*models.Mock, error) {
	return d.GetUnFilteredMocks()
}
func (d *exactGenericTestDB) UpdateFilteredMock(old *models.Mock, newMock *models.Mock) bool {
	return false
}
func (d *exactGenericTestDB) FlagMockAsUsed(m models.Mock) error    { return nil }
func (d *exactGenericTestDB) DeleteFilteredMock(m models.Mock) bool { return false }
func (d *exactGenericTestDB) DeleteUnFilteredMock(m models.Mock) bool {
	return false
}

func buildBoltRunFrameForTest(cypher string, params map[string]any, extra map[string]any) []byte {
	var encVal func(v any) []byte
	encStr := func(s string) []byte {
		n := len(s)
		switch {
		case n < 16:
			return append([]byte{byte(0x80 | n)}, s...)
		case n <= 0xff:
			return append([]byte{0xd0, byte(n)}, s...)
		default:
			var out []byte
			out = append(out, 0xd1, byte(n>>8), byte(n))
			return append(out, s...)
		}
	}
	encMap := func(m map[string]any) []byte {
		n := len(m)
		var out []byte
		if n < 16 {
			out = append(out, byte(0xa0|n))
		} else {
			out = append(out, 0xd8, byte(n))
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		for i := 0; i < len(keys); i++ {
			for j := i + 1; j < len(keys); j++ {
				if keys[j] < keys[i] {
					keys[i], keys[j] = keys[j], keys[i]
				}
			}
		}
		for _, k := range keys {
			out = append(out, encStr(k)...)
			out = append(out, encVal(m[k])...)
		}
		return out
	}
	encVal = func(v any) []byte {
		switch x := v.(type) {
		case string:
			return encStr(x)
		case int:
			if x >= -16 && x <= 127 {
				return []byte{byte(int8(x))}
			}
			var buf [9]byte
			buf[0] = 0xcb
			binary.BigEndian.PutUint64(buf[1:], uint64(int64(x)))
			return buf[:]
		case []string:
			var out []byte
			if len(x) < 16 {
				out = append(out, byte(0x90|len(x)))
			} else {
				out = append(out, 0xd4, byte(len(x)))
			}
			for _, s := range x {
				out = append(out, encStr(s)...)
			}
			return out
		case map[string]any:
			return encMap(x)
		default:
			return []byte{0xc0}
		}
	}

	var body []byte
	body = append(body, 0xb3, 0x10) // RUN struct (3 fields)
	body = append(body, encStr(cypher)...)
	body = append(body, encMap(params)...)
	body = append(body, encMap(extra)...)

	var frame []byte
	for off := 0; off < len(body); {
		n := len(body) - off
		if n > 16384 {
			n = 16384
		}
		frame = append(frame, byte(n>>8), byte(n))
		frame = append(frame, body[off:off+n]...)
		off += n
	}
	frame = append(frame, 0x00, 0x00)
	return frame
}

func makeLeafIndexTestBinMock(name string, req, resp []byte, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.GENERIC,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks"},
			GenericRequests: []models.Payload{{
				Origin: models.FromClient,
				Message: []models.OutputBinary{{
					Type: binaryPayload,
					Data: base64.StdEncoding.EncodeToString(req),
				}},
			}},
			GenericResponses: []models.Payload{{
				Origin: models.FromServer,
				Message: []models.OutputBinary{{
					Type: models.String,
					Data: string(resp),
				}},
			}},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime: models.LifetimePerTest,
		},
	}
}

func TestGenericLeafIndexAndBinaryEdgeInvariants(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC)
	recAt := now.Add(-5 * time.Minute)
	baseOpts := dynamicval.Options{Now: now, RecordedAt: recAt}

	t.Run("OversizedChineseRecordings_TrimmedPrefixRanksTier1", func(t *testing.T) {
		pad := strings.Repeat("中", 21840) // 65520 bytes -> push key+prefix past 64 KiB boundary
		recRight := []byte(fmt.Sprintf(`{"id":"item-right","pad":"a%s","tail":"%s"}`, pad, strings.Repeat("x", 3*1024*1024)))
		recWrong := []byte(fmt.Sprintf(`{"id":"item-wrong","pad":"%s","tail":"%s"}`, strings.Repeat("b", 65500), strings.Repeat("y", 3*1024*1024)))
		live := []byte(fmt.Sprintf(`{"id":"item-right","pad":"a%s","tail":"%s"}`, pad, strings.Repeat("z", 3*1024*1024)))

		mWrong := makeLeafIndexTestBinMock("m-wrong", recWrong, []byte("wrong"), recAt)
		mRight := makeLeafIndexTestBinMock("m-right", recRight, []byte("right"), recAt.Add(time.Millisecond))
		db := newExactGenericMockDB([]*models.Mock{mWrong, mRight}, nil)

		out := findDynamicValMatchOutcomeWithOpts(ctx, []*models.Mock{mWrong, mRight}, [][]byte{live}, db, baseOpts, zap.NewNop())
		if out.index != 1 {
			t.Fatalf("expected right 3 MiB Chinese recording (idx 1), got idx=%d reason=%q", out.index, out.unclearReason)
		}
	})

	t.Run("CounterBesideCommandRefusesGETvsSET_AndPaidvsVoid_AndAllowsMQTT0x6b31", func(t *testing.T) {
		recGet := append([]byte{0x00, 0x00, 0x00, 0x01}, []byte("GETORDER")...)
		liveSet := append([]byte{0x00, 0x00, 0x00, 0x02}, []byte("SETORDER")...)
		sess := newDynamicMatchSession(ctx, baseOpts, nil, genericDynamicScopeKey{}, false)
		handled, v := matchBinaryFramedTextRuns(sess, recGet, liveSet)
		if !handled || !v.isRefused() {
			t.Fatalf("GETORDER vs SETORDER beside changed 4-byte counter MUST be refused; handled=%v verdict=%v", handled, v)
		}

		recPaid := append([]byte{0x00, 0x00, 0x00, 0x01}, []byte("paid")...)
		liveVoid := append([]byte{0x00, 0x00, 0x00, 0x02}, []byte("void")...)
		sess2 := newDynamicMatchSession(ctx, baseOpts, nil, genericDynamicScopeKey{}, false)
		handled2, v2 := matchBinaryFramedTextRuns(sess2, recPaid, liveVoid)
		if !handled2 || !v2.isRefused() {
			t.Fatalf("paid vs void beside changed 4-byte counter MUST be refused; handled=%v verdict=%v", handled2, v2)
		}

		topic := []byte("orders/new")
		payload := []byte(`{"item":"book","qty":1}`)
		recMQTT := append([]byte{0x32, byte(2 + len(topic) + 2 + len(payload)), 0x00, byte(len(topic))}, topic...)
		recMQTT = append(recMQTT, 0x12, 0x01)
		recMQTT = append(recMQTT, payload...)

		liveMQTT := append([]byte{0x32, byte(2 + len(topic) + 2 + len(payload)), 0x00, byte(len(topic))}, topic...)
		liveMQTT = append(liveMQTT, 0x6b, 0x31) // "k1" — both printable!
		liveMQTT = append(liveMQTT, payload...)

		sess3 := newDynamicMatchSession(ctx, baseOpts, nil, genericDynamicScopeKey{}, false)
		handled3, v3 := matchBinaryFramedTextRuns(sess3, recMQTT, liveMQTT)
		if !handled3 || v3.isRefused() {
			t.Fatalf("MQTT printable packet ID 0x6b31 joining topic+payload must be served as Unclear; handled=%v verdict=%v", handled3, v3)
		}
		if !sess3.framedTextDiff {
			t.Fatalf("MQTT 0x6b31 must stay in Tier 2 (framedTextDiff=true), not opaque Tier 3")
		}

		badPayload := []byte(`{"item":"bike","qty":1}`)
		liveMQTTBad := append([]byte{0x32, byte(2 + len(topic) + 2 + len(badPayload)), 0x00, byte(len(topic))}, topic...)
		liveMQTTBad = append(liveMQTTBad, 0x6b, 0x31)
		liveMQTTBad = append(liveMQTTBad, badPayload...)

		sess4 := newDynamicMatchSession(ctx, baseOpts, nil, genericDynamicScopeKey{}, false)
		handled4, v4 := matchBinaryFramedTextRuns(sess4, recMQTT, liveMQTTBad)
		if !handled4 || !v4.isRefused() {
			t.Fatalf("MQTT 0x6b31 with changed payload (book->bike) MUST be refused; handled=%v verdict=%v", handled4, v4)
		}
	})

	t.Run("LargeWriteNotRead", func(t *testing.T) {
		longSelectLock := []byte("SELECT id FROM items WHERE note = '" + strings.Repeat("x", 70000) + "' FOR UPDATE")
		if isGenericReadRequest([][]byte{longSelectLock}) {
			t.Fatalf(">64 KB SELECT with FOR UPDATE past 64 KiB must NOT be classified as read")
		}

		bigMatch := buildBoltRunFrameForTest("MATCH (i:Item) WHERE i.code = $c RETURN i", map[string]any{"c": strings.Repeat("k", 68000)}, map[string]any{"db": "neo4j"})
		writeRun := buildBoltRunFrameForTest("CREATE (n:Note {x: $x}) RETURN n", map[string]any{"x": "v"}, map[string]any{"db": "neo4j"})
		combined := append(bigMatch, writeRun...)
		if isGenericReadRequest([][]byte{combined}) {
			t.Fatalf(">64 KB Bolt RUN(MATCH)+RUN(CREATE) must NOT be classified as read")
		}
	})

	t.Run("UserParamBookmarksStillRefused", func(t *testing.T) {
		recUserParam := buildBoltRunFrameForTest("MATCH (n:User {id: $id}) RETURN n", map[string]any{"id": "u1", "bookmarks": "yes"}, map[string]any{"db": "neo4j"})
		liveUserParam := buildBoltRunFrameForTest("MATCH (n:User {id: $id}) RETURN n", map[string]any{"id": "u1"}, map[string]any{"db": "neo4j"})
		sess := newDynamicMatchSession(ctx, baseOpts, nil, genericDynamicScopeKey{}, false)
		handled, v := matchBoltPackStreamMessageWithPrep(sess, prepareGenericPayload(recUserParam, false), prepareGenericPayload(liveUserParam, true))
		if !handled || !v.isRefused() {
			t.Fatalf("missing user parameter named 'bookmarks' in RUN field 1 MUST be refused; handled=%v verdict=%v", handled, v)
		}
	})

	t.Run("LiveReferencesBoundValue_No512Cap_AndBoltSupport", func(t *testing.T) {
		echo := &genericDynamicEchoState{
			scopes: make(map[genericDynamicScopeKey]*genericDynamicScopeBindings),
		}
		scopeKey := genericDynamicScopeKey{scope: "test-1"}
		boundUUID := "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
		echo.scopes[scopeKey] = &genericDynamicScopeBindings{
			bound:    map[string]string{"550e8400-e29b-41d4-a716-446655440000": boundUUID},
			revBound: map[string]string{boundUUID: "550e8400-e29b-41d4-a716-446655440000"},
		}
		longProse := strings.Repeat("simple word alpha beta gamma delta ", 140) // 840 words
		jsonNoRef := prepareGenericPayload([]byte(fmt.Sprintf(`{"body":"%s"}`, longProse)), true)
		if echo.liveReferencesBoundValue(scopeKey, true, jsonNoRef) {
			t.Fatalf("840-word JSON prose without bound UUID must return false")
		}
		boltNoRef := prepareGenericPayload(buildBoltRunFrameForTest("CREATE (n:Note {body: $body})", map[string]any{"body": longProse}, map[string]any{"db": "neo4j"}), true)
		if echo.liveReferencesBoundValue(scopeKey, true, boltNoRef) {
			t.Fatalf("840-word Bolt prose without bound UUID must return false")
		}
		longWithRef := longProse + " " + boundUUID
		jsonWithRef := prepareGenericPayload([]byte(fmt.Sprintf(`{"body":"%s"}`, longWithRef)), true)
		if !echo.liveReferencesBoundValue(scopeKey, true, jsonWithRef) {
			t.Fatalf("bound UUID past word #700 in JSON must return true")
		}
		boltWithRef := prepareGenericPayload(buildBoltRunFrameForTest("CREATE (n:Note {body: $body})", map[string]any{"body": longWithRef}, map[string]any{"db": "neo4j"}), true)
		if !echo.liveReferencesBoundValue(scopeKey, true, boltWithRef) {
			t.Fatalf("bound UUID past word #700 in Bolt must return true")
		}
	})

	t.Run("SentenceWithOrderUUID_DoesNotEarlyStopAtWrongRecording", func(t *testing.T) {
		const n = 45
		mocks := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			txt := fmt.Sprintf("Payment received for order ord_550e8400-e29b-41d4-a716-44665544%04d. We will email you a copy of the invoice when it ships. Gift wrapping was requested.", i)
			if i == 40 {
				txt = "Payment received for order ord_550e8400-e29b-41d4-a716-446655440040. We will email you a copy of the invoice when it ships."
			}
			req := []byte(fmt.Sprintf(`{"id":"550e8400-e29b-41d4-a716-44665544%04d","text":"%s"}`, i, txt))
			mocks[i] = makeLeafIndexTestBinMock(fmt.Sprintf("ord-%02d", i), req, []byte(fmt.Sprintf("r-%02d", i)), recAt.Add(time.Duration(i)*time.Millisecond))
		}
		live := []byte(`{"id":"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d","text":"Payment received for order ord_9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d. We will email you a copy of the invoice when it ships."}`)
		db := newExactGenericMockDB(mocks, nil)
		echo, ep, _, _ := getGenericDynamicEcho(db)
		snap := &genericStagedSnapshot{ownAll: mocks}
		_ = snap.ownLeafHint(0, echo, ep).getOrBuild(ctx)

		fullOut := findDynamicValMatchOutcomeWithOpts(ctx, mocks, [][]byte{live}, db, baseOpts, zap.NewNop())
		fastOut := findDynamicValMatchOutcomeWithOptsSkippingBucket(ctx, mocks, [][]byte{live}, db, baseOpts, zap.NewNop(), false, nil, snap.ownLeafHint(0, echo, ep))
		if fullOut.index != 40 || fastOut.index != fullOut.index {
			t.Fatalf("sentence with embedded order UUID mismatch: full=%d fast=%d (want 40)", fullOut.index, fastOut.index)
		}
	})

	t.Run("IndexHitPrioritization_PreservesTieBreakOrder", func(t *testing.T) {
		const n = 45
		mocks := make([]*models.Mock, n)
		liveText := strings.Repeat("plain english prose words without any identifiers or numbers ", 2) // > 64 B
		otherText := strings.Repeat("completely different plain english sentences for template ", 2)
		for i := 0; i < n; i++ {
			ref := fmt.Sprintf("ref-%02d-extra-long-unclear-prose-to-force-unclear-verdict-instead-of-refusal", i)
			txt := otherText + fmt.Sprintf("section %d", i)
			if i == 5 {
				ref = "shared-live-ref-code"
			}
			if i == 40 {
				txt = liveText
			}
			req := []byte(fmt.Sprintf(`{"ref":"%s","body":"%s"}`, ref, txt))
			mocks[i] = makeLeafIndexTestBinMock(fmt.Sprintf("tie-%02d", i), req, []byte(fmt.Sprintf("r-%02d", i)), recAt.Add(time.Duration(i)*time.Millisecond))
		}
		live := []byte(fmt.Sprintf(`{"ref":"shared-live-ref-code","body":"%s"}`, liveText))
		db := newExactGenericMockDB(mocks, nil)
		echo, ep, _, _ := getGenericDynamicEcho(db)
		snap := &genericStagedSnapshot{ownAll: mocks}
		_ = snap.ownLeafHint(0, echo, ep).getOrBuild(ctx)

		fullOut := findDynamicValMatchOutcomeWithOpts(ctx, mocks, [][]byte{live}, db, baseOpts, zap.NewNop())
		fastOut := findDynamicValMatchOutcomeWithOptsSkippingBucket(ctx, mocks, [][]byte{live}, db, baseOpts, zap.NewNop(), false, nil, snap.ownLeafHint(0, echo, ep))
		if fastOut.index != fullOut.index {
			t.Fatalf("prioritized tie-break mismatch: full=%d fast=%d", fullOut.index, fastOut.index)
		}
	})

	t.Run("MidnightUTC_PostMidnightRecordingWins", func(t *testing.T) {
		const n = 40
		replayNow := time.Date(2026, 12, 26, 2, 0, 0, 0, time.UTC)
		beforeMid := time.Date(2026, 12, 25, 23, 59, 0, 0, time.UTC)
		afterMid := time.Date(2026, 12, 26, 0, 1, 0, 0, time.UTC)
		optsMid := dynamicval.Options{Now: replayNow, RecordedAt: beforeMid}

		mocks := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			ts := beforeMid.Add(time.Duration(i) * time.Millisecond)
			if i == 35 {
				ts = afterMid
			}
			body := fmt.Sprintf("plain prose paragraph number %d with ordinary words to exceed sixty four bytes cleanly", i)
			req := []byte(fmt.Sprintf(`{"due":"2027-01-15","body":"%s"}`, body))
			mocks[i] = makeLeafIndexTestBinMock(fmt.Sprintf("mid-%02d", i), req, []byte(fmt.Sprintf("r-%02d", i)), ts)
		}
		live := []byte(`{"due":"2027-01-15","body":"brand new plain prose paragraph with ordinary words exceeding sixty four bytes cleanly"}`)
		db := newExactGenericMockDB(mocks, nil)
		echo, ep, _, _ := getGenericDynamicEcho(db)
		snap := &genericStagedSnapshot{ownAll: mocks}
		_ = snap.ownLeafHint(0, echo, ep).getOrBuild(ctx)

		fullOut := findDynamicValMatchOutcomeWithOpts(ctx, mocks, [][]byte{live}, db, optsMid, zap.NewNop())
		fastOut := findDynamicValMatchOutcomeWithOptsSkippingBucket(ctx, mocks, [][]byte{live}, db, optsMid, zap.NewNop(), false, nil, snap.ownLeafHint(0, echo, ep))
		if fullOut.index != 35 || fastOut.index != fullOut.index {
			t.Fatalf("midnight UTC mismatch: full=%d fast=%d (want 35)", fullOut.index, fastOut.index)
		}
	})

	t.Run("MostlyDifferentTextRanksBehindOtherUnclearAndGuardedInLeafIndex", func(t *testing.T) {
		// 1. Tier-1 ranking: mostlyDiffTextCount=0 strictly outranks mostlyDiffTextCount=1,
		//    and sameTemplateDiffDateCount=1 outranks plain unclear.
		cands := []genericDynamicFit{
			{idx: 0, unclearCount: 1, mostlyDiffTextCount: 1},
			{idx: 1, unclearCount: 1, mostlyDiffTextCount: 0},
			{idx: 2, unclearCount: 1, mostlyDiffTextCount: 0, sameTemplateDiffDateCount: 1},
		}
		best, ok := pickTieredGenericDynamicFit(cands, nil, nil)
		if !ok || best.idx != 2 {
			t.Fatalf("expected sameTemplateDiffDateCount fit (idx 2) to win, got ok=%v idx=%d", ok, best.idx)
		}
		best2, ok2 := pickTieredGenericDynamicFit(cands[:2], nil, nil)
		if !ok2 || best2.idx != 1 {
			t.Fatalf("expected non-mostly-different-text fit (idx 1) to beat idx 0, got ok=%v idx=%d", ok2, best2.idx)
		}

		// 2. Leaf-index early-stop guard: shared vocabulary MUST disable early-stop
		//    when mostlyDiffTextCount > 0, while completely disjoint vocabulary MAY stop.
		sharedRec := `{"body":"alpha bravo charlie delta echo foxtrot golf hotel india juliet kilo lima mike"}`
		m := makeLeafIndexTestBinMock("vocab-0", []byte(sharedRec), []byte("ok"), recAt)
		echo := &genericDynamicEchoState{parsed: make(map[*models.Mock]*preparedGenericPayload)}
		snapIdx, okIdx := buildGenericBucketLeafIndex(ctx, []*models.Mock{m}, echo, 1)
		if !okIdx || !snapIdx.indexComplete {
			t.Fatalf("expected complete leaf index")
		}

		sharedLiveText := "alpha bravo charlie delta echo foxtrot golf hotel november oscar papa quebec"
		sharedLivePrep := prepareGenericPayload([]byte(fmt.Sprintf(`{"body":"%s"}`, sharedLiveText)), true)
		sharedSig := extractLiveLeafIndexSignals(sharedLivePrep, snapIdx, 0, 1, baseOpts)
		hShared := hashLeafString64(sharedLiveText)
		fitShared := genericDynamicFit{
			idx:                  0,
			recordedAt:           recAt,
			unclearCount:         1,
			mostlyDiffTextCount:  1,
			unclearLeafHashes:    []uint64{hShared},
			mostlyDiffLeafHashes: []uint64{hShared},
		}
		if isTier1UnclearFitProvablyUnbeatable(fitShared, snapIdx, sharedSig, false, false, false, 0, now) {
			t.Fatalf("shared-vocab mostly-different-text fit must NOT early-stop")
		}

		disjointLiveText := "unicorn rainbow quartz velvet marble saffron orchid glacier canyon summit meadow"
		disjointLivePrep := prepareGenericPayload([]byte(fmt.Sprintf(`{"body":"%s"}`, disjointLiveText)), true)
		disjointSig := extractLiveLeafIndexSignals(disjointLivePrep, snapIdx, 0, 1, baseOpts)
		hDisjoint := hashLeafString64(disjointLiveText)
		fitDisjoint := genericDynamicFit{
			idx:                  0,
			recordedAt:           recAt,
			unclearCount:         1,
			mostlyDiffTextCount:  1,
			unclearLeafHashes:    []uint64{hDisjoint},
			mostlyDiffLeafHashes: []uint64{hDisjoint},
		}
		if !isTier1UnclearFitProvablyUnbeatable(fitDisjoint, snapIdx, disjointSig, false, false, false, 0, now) {
			t.Fatalf("disjoint-vocab mostly-different-text fit SHOULD early-stop")
		}
	})
}
