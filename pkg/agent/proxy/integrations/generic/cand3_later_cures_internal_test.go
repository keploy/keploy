package generic

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type l4S12UsedStubDB struct {
	integrations.MockMemDb
	used map[string]bool
}

func (d *l4S12UsedStubDB) BackgroundCursor() (integrations.MockCursor, bool) { return nil, true }

var _ integrations.BackgroundCursor = (*l4S12UsedStubDB)(nil)

func (d *l4S12UsedStubDB) IsRecordingUsed(m *models.Mock) bool {
	return m != nil && d.used[m.Name]
}
func (d *l4S12UsedStubDB) OwnedByTest(*models.Mock) (bool, bool)         { return true, true }
func (d *l4S12UsedStubDB) InRecordedTestWindow(time.Time) (bool, bool)   { return true, true }
func (d *l4S12UsedStubDB) IsOutsideEveryTestRecording(*models.Mock) bool { return false }

// TestL4_OutsideRuleASecondLook_EqualBinaryFrameBeforeS12UsedCheck verifies L4
// directly on outsideRuleASecondLook: an exact-equal non-read, non-login
// binary frame whose per-test recording was already used inside a test in an
// S12 background set is still answered non-consumingly between tests.
func TestL4_OutsideRuleASecondLook_EqualBinaryFrameBeforeS12UsedCheck(t *testing.T) {
	hbReq := []byte{0x7F, 0x00, 0xCA, 0xFE, 0x11, 0x22, 0x33, 0x44}
	hbResp := []byte{0x7F, 0x01, 0x00, 0x04, 'O', 'K', 'H', 'B'}
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	t3Frame := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.GENERIC,
		Name:    "t3-used-hb",
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "config",
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
			},
			ReqTimestampMock: base.Add(32 * time.Second),
			ResTimestampMock: base.Add(32*time.Second + time.Millisecond),
			GenericRequests: []models.Payload{{
				Origin:  models.FromClient,
				Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(hbReq)}},
			}},
			GenericResponses: []models.Payload{{
				Origin:  models.FromServer,
				Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(hbResp)}},
			}},
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime: models.LifetimePerTest,
		},
	}

	db := &l4S12UsedStubDB{used: map[string]bool{t3Frame.Name: true}}
	resp, ok := outsideRuleASecondLook(
		context.Background(),
		zap.NewNop(),
		db,
		[][]byte{hbReq},
		nil,
		[]*models.Mock{t3Frame},
		dynamicval.Options{Now: base.Add(time.Minute)},
		false,
	)
	if !ok || len(resp) == 0 {
		t.Fatalf("L4 exact binary frame refused by S12 used check: ok=%v len(resp)=%d", ok, len(resp))
	}
}

type l3TestOwnedStubDB struct {
	integrations.MockMemDb
	owned map[string]bool
}

func (d *l3TestOwnedStubDB) OwnedByTest(m *models.Mock) (bool, bool) {
	if m == nil {
		return false, true
	}
	return d.owned[m.Name], true
}

func (d *l3TestOwnedStubDB) InRecordedTestWindow(time.Time) (bool, bool) {
	return false, true
}

// TestL2_NormalizeTDSSQLForShapeKey_PreservesInlineKindDiscriminator verifies
// that plain 0x01 SQL batches preserve short static discriminator string
// literals (e.g. 'one' vs 'noted' on a kind column) while still stripping SQL
// comments and normalizing non-discriminator literals.
func TestL2_NormalizeTDSSQLForShapeKey_PreservesInlineKindDiscriminator(t *testing.T) {
	qOne := "/* beat */ INSERT INTO batch_log (kind, note) OUTPUT INSERTED.n VALUES ('one', 'ts-a') -- trailing"
	qNoted := "/* beat */ INSERT INTO batch_log (kind, note) OUTPUT INSERTED.n VALUES ('noted', 'ts-b') -- trailing"
	sOne := normalizeTDSSQLForShapeKey(qOne)
	sNoted := normalizeTDSSQLForShapeKey(qNoted)
	if sOne == sNoted {
		t.Fatalf("inline SQL batch kind discriminator did not split ShapeKey: both normalized to %q", sOne)
	}
	// Non-discriminator literal changes must still normalize identically.
	qOneAlt := "INSERT INTO batch_log (kind, note) OUTPUT INSERTED.n VALUES ('one', 'different-note')"
	if sAlt := normalizeTDSSQLForShapeKey(qOneAlt); sAlt != sOne {
		t.Fatalf("non-discriminator literal changed ShapeKey: %q vs %q", sAlt, sOne)
	}
}

// TestL3_OutsideMockOwnedByTest_ChecksOwnershipBeforeDecode verifies that
// outsideMockOwnedByTest checks cheap ownership/window predicates BEFORE
// decoding the recording payload, and still exempts in-window logins when
// ownership IS true.
func TestL3_OutsideMockOwnedByTest_ChecksOwnershipBeforeDecode(t *testing.T) {
	db := &l3TestOwnedStubDB{owned: map[string]bool{"owned-login": true, "owned-read": true}}

	// Non-owned mock carrying a valid base64 MS-TDS SELECT: must return false
	// without decoding. Measure 6,000 calls on a non-owned large binary mock
	// to prove no base64 decode runs when not owned.
	bigPayload := make([]byte, 8192)
	for i := range bigPayload {
		bigPayload[i] = byte(i%251 + 1)
	}
	nonOwned := &models.Mock{
		Kind: models.GENERIC,
		Name: "outside-big",
		Spec: models.MockSpec{
			GenericRequests: []models.Payload{{
				Origin: models.FromClient,
				Message: []models.OutputBinary{{
					Type: "binary",
					Data: base64.StdEncoding.EncodeToString(bigPayload),
				}},
			}},
		},
	}
	// Warm once.
	if outsideMockOwnedByTest(db, nonOwned) {
		t.Fatal("non-owned mock reported as owned")
	}
	start := time.Now()
	const iters = 6000
	for i := 0; i < iters; i++ {
		if outsideMockOwnedByTest(db, nonOwned) {
			t.Fatal("non-owned mock reported as owned")
		}
	}
	elapsed := time.Since(start)
	// Without decoding, 6,000 ownership checks take < 5ms even under -race;
	// base64-decoding 8KB x 6,000 (~48 MB) takes 40-150ms.
	if elapsed > 15*time.Millisecond {
		t.Fatalf("outsideMockOwnedByTest decoded non-owned mock: 6,000 checks took %v (want <= 15ms)", elapsed)
	}

	// Owned MS-TDS PreLogin (0x12) must STILL be exempted as a login/handshake.
	prelogin := make([]byte, 16)
	prelogin[0] = 0x12
	prelogin[1] = 0x01
	binary.BigEndian.PutUint16(prelogin[2:4], uint16(len(prelogin)))
	ownedLogin := &models.Mock{
		Kind: models.GENERIC,
		Name: "owned-login",
		Spec: models.MockSpec{
			GenericRequests: []models.Payload{{
				Origin: models.FromClient,
				Message: []models.OutputBinary{{
					Type: "binary",
					Data: base64.StdEncoding.EncodeToString(prelogin),
				}},
			}},
		},
	}
	if outsideMockOwnedByTest(db, ownedLogin) {
		t.Fatal("owned handshake/login must remain exempt (return false)")
	}
	ownedRead := &models.Mock{
		Kind: models.GENERIC,
		Name: "owned-read",
		Spec: models.MockSpec{
			GenericRequests: []models.Payload{{
				Origin: models.FromClient,
				Message: []models.OutputBinary{{
					Type: models.String,
					Data: `{"op":"get","user":"alice"}`,
				}},
			}},
		},
	}
	if !outsideMockOwnedByTest(db, ownedRead) {
		t.Fatal("owned non-login read must return true")
	}
}

// TestTDS_JSONParamOwnerFieldsUnpacked verifies that extractGenericOutsideOwnerFields
// unpacks scalar JSON object fields inside MS-TDS NVARCHAR parameters (such as
// INSERT ... VALUES (@p1) carrying {"worker":"mailer-bravo","ts":"..."}) so
// FilterOutsideFieldOwners can match the worker/tenant field directly.
func TestTDS_JSONParamOwnerFieldsUnpacked(t *testing.T) {
	encodeU16 := func(s string) []byte {
		out := make([]byte, 0, len(s)*2)
		for _, r := range s {
			out = append(out, byte(r), byte(r>>8))
		}
		return out
	}
	appendNVar := func(dst []byte, name, val string) []byte {
		dst = append(dst, byte(len(name)))
		dst = append(dst, encodeU16(name)...)
		dst = append(dst, 0x00, 0xe7)
		u := encodeU16(val)
		var ml [2]byte
		binary.LittleEndian.PutUint16(ml[:], 4000)
		dst = append(dst, ml[:]...)
		dst = append(dst, 0x09, 0x04, 0xd0, 0x00, 0x34)
		var vl [2]byte
		binary.LittleEndian.PutUint16(vl[:], uint16(len(u)))
		dst = append(dst, vl[:]...)
		return append(dst, u...)
	}
	body := make([]byte, 22)
	binary.LittleEndian.PutUint32(body[0:4], 22)
	binary.LittleEndian.PutUint32(body[4:8], 18)
	binary.LittleEndian.PutUint16(body[8:10], 2)
	body = append(body, 0xff, 0xff, 0x0a, 0x00, 0x00, 0x00)
	body = appendNVar(body, "", "INSERT INTO v_more_beat1(payload) OUTPUT INSERTED.n VALUES (@p1)")
	body = appendNVar(body, "", "@p1 nvarchar(4000)")
	body = appendNVar(body, "@p1", `{"worker":"mailer-bravo","ts":"2026-12-27T15:37:10.123456Z"}`)
	pkt := make([]byte, 8+len(body))
	pkt[0] = 0x03
	pkt[1] = 0x01
	binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
	pkt[6] = 0x01
	copy(pkt[8:], body)

	vals, names := extractGenericOutsideOwnerFields(pkt)
	foundWorker := false
	for k, v := range vals {
		if names[k] == "worker" && v == "mailer-bravo" {
			foundWorker = true
			break
		}
	}
	if !foundWorker {
		t.Fatalf("expected unpacked worker=mailer-bravo from TDS JSON param, got vals=%v names=%v", vals, names)
	}
}

type nonExactTestStubDB struct {
	integrations.MockMemDb
	mu           sync.Mutex
	mocks        []*models.Mock
	used         map[string]bool
	sessionCalls atomic.Int64
	stagedGen    atomic.Uint64
	outRev       atomic.Uint64
	winActive    atomic.Bool
	runPlace     models.RunPlace
	kept         sync.Map
}

func (d *nonExactTestStubDB) GetSessionMocks() ([]*models.Mock, error) {
	d.sessionCalls.Add(1)
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]*models.Mock, 0, len(d.mocks))
	for _, m := range d.mocks {
		if m != nil && !d.used[m.Name] {
			out = append(out, m)
		}
	}
	return out, nil
}
func (d *nonExactTestStubDB) UpdateUnFilteredMock(old *models.Mock, _ *models.Mock) bool {
	if old == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.used[old.Name] {
		return false
	}
	if d.used == nil {
		d.used = make(map[string]bool)
	}
	d.used[old.Name] = true
	d.stagedGen.Add(1)
	return true
}
func (d *nonExactTestStubDB) DeleteFilteredMock(m models.Mock) bool {
	return d.UpdateUnFilteredMock(&m, &m)
}
func (d *nonExactTestStubDB) MarkMockAsUsed(m models.Mock) bool {
	return d.UpdateUnFilteredMock(&m, &m)
}
func (d *nonExactTestStubDB) ExactServing() bool       { return false }
func (d *nonExactTestStubDB) ExactMatchingArmed() bool { return true }
func (d *nonExactTestStubDB) IsTestWindowActive() bool { return d.winActive.Load() }
func (d *nonExactTestStubDB) HasFirstTestFired() bool  { return true }
func (d *nonExactTestStubDB) WindowSnapshot() models.WindowSnapshot {
	return models.WindowSnapshot{Active: d.winActive.Load(), FirstTestFired: true}
}
func (d *nonExactTestStubDB) StagingEpoch() uint64 { return 1 }
func (d *nonExactTestStubDB) StagingGeneration() uint64 {
	return d.stagedGen.Load()
}
func (d *nonExactTestStubDB) StagingGenerationByKind(models.Kind) uint64 {
	return d.stagedGen.Load()
}
func (d *nonExactTestStubDB) MockSpent(name string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.used[name]
}
func (d *nonExactTestStubDB) OutsidePoolRevision(models.Kind) uint64 {
	return d.outRev.Load()
}
func (d *nonExactTestStubDB) RunPlace() models.RunPlace          { return d.runPlace }
func (d *nonExactTestStubDB) RunPlaceChanged() <-chan struct{}   { return nil }
func (d *nonExactTestStubDB) OpenTestRecordings() []*models.Mock { return nil }
func (d *nonExactTestStubDB) ClaimHold(string) bool              { return false }
func (d *nonExactTestStubDB) IdleUntilRunPlaceChanges(<-chan struct{}, func() func()) (func(), bool) {
	return nil, false
}
func (d *nonExactTestStubDB) Keep(key any, init func() any) (any, bool) {
	if v, ok := d.kept.Load(key); ok {
		return v, true
	}
	v := init()
	actual, _ := d.kept.LoadOrStore(key, v)
	return actual, true
}

var (
	_ integrations.ExactServingReader               = (*nonExactTestStubDB)(nil)
	_ integrations.ExactMatchingReader              = (*nonExactTestStubDB)(nil)
	_ integrations.StagingGenerations               = (*nonExactTestStubDB)(nil)
	_ integrations.ParserKeep                       = (*nonExactTestStubDB)(nil)
	_ integrations.RunPlacer                        = (*nonExactTestStubDB)(nil)
	_ integrations.RecordingUsedChecker             = (*nonExactTestStubDB)(nil)
	_ integrations.OutsideEveryTestRecordingChecker = (*nonExactTestStubDB)(nil)
)

func (d *nonExactTestStubDB) WhenRestaged(func()) func() { return func() {} }
func (d *nonExactTestStubDB) IsRecordingUsed(m *models.Mock) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return m != nil && d.used[m.Name]
}
func (d *nonExactTestStubDB) IsOutsideEveryTestRecording(*models.Mock) bool { return true }

// TestNonExactStagedSnapshot_SharedAcrossConcurrentConsumes verifies that
// non-exact consumes bumping StagingGeneration while OutsidePoolRevision and
// WindowSnapshot stay flat reuse a single staged snapshot build instead of
// rebuilding GetSessionMocks per call.
func TestNonExactStagedSnapshot_SharedAcrossConcurrentConsumes(t *testing.T) {
	const total = 120
	reqBytes := []byte("SELECT value FROM own WHERE id = 1500001")
	mocks := make([]*models.Mock, total)
	for i := 0; i < total; i++ {
		mocks[i] = &models.Mock{
			Kind: models.GENERIC,
			Name: fmt.Sprintf("m-%d", i),
			Spec: models.MockSpec{
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: models.String, Data: string(reqBytes)}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: models.String, Data: "own-1500001"}},
				}},
			},
		}
	}
	db := &nonExactTestStubDB{mocks: mocks}
	db.stagedGen.Store(1)
	db.outRev.Store(1)
	db.winActive.Store(false)

	var wg sync.WaitGroup
	var okCount atomic.Int64
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, resp, err := fuzzyMatch(context.Background(), zap.NewNop(), [][]byte{reqBytes}, db)
			if err == nil && ok && len(resp) > 0 && resp[0].Message[0].Data == "own-1500001" {
				okCount.Add(1)
			}
		}()
	}
	wg.Wait()
	if okCount.Load() != 64 {
		t.Fatalf("expected 64/64 concurrent hits, got %d", okCount.Load())
	}
	if calls := db.sessionCalls.Load(); calls != 1 {
		t.Fatalf("expected exactly 1 GetSessionMocks snapshot build across 64 concurrent non-exact consumes, got %d", calls)
	}
}

// TestNonExactStagedSnapshot_DynamicBurstAndNewerBaseGen verifies that a
// concurrent dynamic-read burst causing >8 lost Door (d) consumes stays inside
// the single shared non-exact snapshot without falling back to GetSessionMocks
// and that callers sampling an older gen still reuse a fresher snapshot build.
func TestNonExactStagedSnapshot_DynamicBurstAndNewerBaseGen(t *testing.T) {
	const total = 48
	mocks := make([]*models.Mock, total)
	for i := 0; i < total; i++ {
		req := fmt.Sprintf(`{"op":"login","pid":"rec-%d"}`, i)
		mocks[i] = &models.Mock{
			Kind: models.GENERIC,
			Name: fmt.Sprintf("dyn-%d", i),
			Spec: models.MockSpec{
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: models.String, Data: req}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: models.String, Data: "ok"}},
				}},
			},
		}
	}
	db := &nonExactTestStubDB{mocks: mocks}
	db.stagedGen.Store(1)
	db.outRev.Store(1)
	db.winActive.Store(false)

	var wg sync.WaitGroup
	var okCount atomic.Int64
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			live := []byte(fmt.Sprintf(`{"op":"login","pid":"live-%d"}`, id))
			ok, resp, err := fuzzyMatch(context.Background(), zap.NewNop(), [][]byte{live}, db)
			if err == nil && ok && len(resp) > 0 && resp[0].Message[0].Data == "ok" {
				okCount.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if okCount.Load() != 32 {
		t.Fatalf("expected 32/32 concurrent dynamic hits, got %d", okCount.Load())
	}
	if calls := db.sessionCalls.Load(); calls != 1 {
		t.Fatalf("expected 1 GetSessionMocks snapshot build across 32 concurrent dynamic consumes, got %d", calls)
	}
}

// TestFindAnsweredOwnDynamicRead_WaitsForInFlightLiveTake verifies that a
// concurrent dynamic-read caller waits briefly for an in-flight live consume
// to finish recording its answered entry instead of missing.
func TestFindAnsweredOwnDynamicRead_WaitsForInFlightLiveTake(t *testing.T) {
	db := &nonExactTestStubDB{}
	db.stagedGen.Store(1)
	db.outRev.Store(1)
	db.winActive.Store(true)

	req1 := []byte(`{"op":"login","pid":"1001"}`)
	req2 := []byte(`{"op":"login","pid":"1002"}`)
	m := &models.Mock{
		Kind: models.GENERIC,
		Name: "login-1",
		Spec: models.MockSpec{
			GenericRequests: []models.Payload{{
				Origin:  models.FromClient,
				Message: []models.OutputBinary{{Type: models.String, Data: string(req1)}},
			}},
			GenericResponses: []models.Payload{{
				Origin:  models.FromServer,
				Message: []models.OutputBinary{{Type: models.String, Data: "login-ok"}},
			}},
		},
	}

	st, _, scopeKey, hasScope := getGenericDynamicEcho(db)
	if st == nil || !hasScope {
		t.Fatal("expected generic dynamic echo state")
	}
	st.inFlightLiveTakes.Add(1)
	go func() {
		time.Sleep(2 * time.Millisecond)
		st.mu.Lock()
		st.ensureScopeLocked(scopeKey)
		sc := st.scopes[scopeKey]
		sc.answeredOwnMocks = append(sc.answeredOwnMocks, genericAnsweredOwnEntry{
			mock:     m,
			liveMock: m,
		})
		st.mu.Unlock()
		st.inFlightLiveTakes.Add(-1)
	}()

	got, _, ok := findAnsweredOwnDynamicRead(context.Background(), db, [][]byte{req2}, dynamicval.Options{}, zap.NewNop(), true)
	if !ok || got != m {
		t.Fatalf("expected findAnsweredOwnDynamicRead to wait for in-flight take and hit login-1, got ok=%v m=%v", ok, got)
	}
}

type loadErrShapeBucketStubDB struct {
	*nonExactTestStubDB
	failIdx  int
	failHits int
	gen      uint64
}

var (
	_ integrations.AllRecordedSetRanger = (*loadErrShapeBucketStubDB)(nil)
	_ integrations.RecordedSetGenReader = (*loadErrShapeBucketStubDB)(nil)
)

func (d *loadErrShapeBucketStubDB) ExactMatching() bool    { return true }
func (d *loadErrShapeBucketStubDB) BeforeFirstTest() bool  { return false }
func (d *loadErrShapeBucketStubDB) RecordedSetGen() uint64 { return d.gen }
func (d *loadErrShapeBucketStubDB) CurrentTestWindow() (time.Time, time.Time) {
	return time.Time{}, time.Time{}
}
func (d *loadErrShapeBucketStubDB) RangeAllRecordedSet(fn func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	for i, m := range d.mocks {
		idx := i
		mk := m
		if !fn(mk.Name, func() (*models.Mock, error) {
			if idx == d.failIdx {
				d.failHits++
				return nil, errors.New("simulated disk read error")
			}
			return mk, nil
		}) {
			break
		}
	}
	return true, nil
}

// TestGenericShapeBucket_LoadErrorAbortsBuildAndProof verifies that a failed
// disk load inside RangeAllRecordedSet never produces a Complete=true index
// (which would turn missing rows into NeverRecorded) and aborts the weekday
// shape proof instead of caching a partial/false proof.
func TestGenericShapeBucket_LoadErrorAbortsBuildAndProof(t *testing.T) {
	recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	mkTextMock := func(name, req, resp string) *models.Mock {
		return &models.Mock{
			Kind: models.GENERIC,
			Name: name,
			Spec: models.MockSpec{
				ReqTimestampMock: recTS,
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: models.String, Data: req}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: models.String, Data: resp}},
				}},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
		}
	}
	mocks := []*models.Mock{
		mkTextMock("u-1", "READ sched 1001 1 2026-12-28\n", "sched-1001\n"),
		mkTextMock("u-2", "READ sched 1002 1 2026-12-28\n", "sched-1002\n"),
		mkTextMock("u-3", "READ sched 1003 8 2026-12-28\n", "sched-1003\n"),
	}
	base := &nonExactTestStubDB{mocks: mocks}
	base.stagedGen.Store(1)
	base.outRev.Store(1)
	db := &loadErrShapeBucketStubDB{nonExactTestStubDB: base, failIdx: 2, gen: 1}

	liveRaw := []byte("READ sched 1001 2 2026-12-29\n")
	live, ok := ExtractGenericShapeBucketLive([][]byte{liveRaw}, liveRaw, nil, 0)
	if !ok {
		t.Fatal("expected ExtractGenericShapeBucketLive ok=true")
	}

	// 1. Index build MUST fail (okIdx=false) when u-3 load returns an error.
	if idx, okIdx := getOrBuildGenericShapeBucketIndexMode(context.Background(), db, "loaderr", live, false, nil, mocks); okIdx || idx != nil {
		t.Fatalf("failed disk load MUST NOT produce a usable ShapeBucketIndex, got ok=%v idx=%v", okIdx, idx)
	}
	if db.failHits == 0 {
		t.Fatal("expected index build to invoke simulated failing load")
	}

	// 2. Weekday proof MUST abort (aborted=true, provenSlots=nil) when u-3
	// fails to load (never skipping the out-of-range row "8").
	prevHits := db.failHits
	proof := getOrComputeGenericProvenWeekdayProof(context.Background(), db, live, mocks)
	if proof == nil || !proof.aborted || len(proof.provenSlots) != 0 || db.failHits == prevHits {
		t.Fatalf("failed disk load MUST abort weekday proof without proving slots, got %+v failHits=%d->%d", proof, prevHits, db.failHits)
	}

	// 2b. Once the transient load error clears, retry builds a complete index
	// and sees u-3 ("8") so weekday proof stays unproved (not aborted).
	db.failIdx = -1
	if idx, okIdx := getOrBuildGenericShapeBucketIndexMode(context.Background(), db, "loaderr", live, false, nil, mocks); !okIdx || idx == nil || idx.NumRecs != 3 {
		t.Fatalf("after load error clears, index build MUST succeed with 3 recs, got ok=%v idx=%v", okIdx, idx)
	}
	proofOK := getOrComputeGenericProvenWeekdayProof(context.Background(), db, live, mocks)
	if proofOK == nil || proofOK.aborted || len(proofOK.provenSlots) != 0 {
		t.Fatalf("after load error clears, u-3 (8) MUST keep weekday unproved with aborted=false, got %+v", proofOK)
	}

	// 3. day_name / dayname are recognized weekday field names.
	if !isTDSWeekdayFieldName("day_name") || !isTDSWeekdayFieldName("dbo.dayname") {
		t.Fatal("expected day_name and dayname to be recognized weekday field names")
	}
}

// TestGenericShapeBucket_SharedReadFallback_PassesPoolAndRefusesUnknownName
// verifies that tryGenericShapeBucketSharedReadFallback passes allMocks and a
// shared poolCache to outsideRuleACandidateAllowed so when the index is
// unusable on >256 recordings ("alice" + "bob"), a never-recorded name ("zed")
// is NEVER answered with "alice"'s row while recorded "alice" still matches.
func TestGenericShapeBucket_SharedReadFallback_PassesPoolAndRefusesUnknownName(t *testing.T) {
	buildTestTDSRPC := func(stmt, paramDecl string, names, vals []string) []byte {
		encodeU16 := func(s string) []byte {
			out := make([]byte, 0, len(s)*2)
			for _, r := range s {
				out = append(out, byte(r), byte(r>>8))
			}
			return out
		}
		appendNVar := func(dst []byte, name, val string) []byte {
			dst = append(dst, byte(len(name)))
			dst = append(dst, encodeU16(name)...)
			dst = append(dst, 0x00, 0xe7)
			u := encodeU16(val)
			var ml [2]byte
			binary.LittleEndian.PutUint16(ml[:], 4000)
			dst = append(dst, ml[:]...)
			dst = append(dst, 0x09, 0x04, 0xd0, 0x00, 0x34)
			var vl [2]byte
			binary.LittleEndian.PutUint16(vl[:], uint16(len(u)))
			dst = append(dst, vl[:]...)
			return append(dst, u...)
		}
		body := make([]byte, 22)
		binary.LittleEndian.PutUint32(body[0:4], 22)
		binary.LittleEndian.PutUint32(body[4:8], 18)
		binary.LittleEndian.PutUint16(body[8:10], 2)
		body = append(body, 0xff, 0xff, 0x0a, 0x00, 0x00, 0x00)
		body = appendNVar(body, "", stmt)
		body = appendNVar(body, "", paramDecl)
		for i := range names {
			body = appendNVar(body, names[i], vals[i])
		}
		pkt := make([]byte, 8+len(body))
		pkt[0] = 0x03
		pkt[1] = 0x01
		binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
		pkt[6] = 0x01
		copy(pkt[8:], body)
		return pkt
	}
	recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)
	mkMock := func(i int, nameVal, day string) *models.Mock {
		pkt := buildTestTDSRPC(
			"SELECT val FROM items WHERE name = @p1 AND day = @p2",
			"@p1 nvarchar(4000),@p2 nvarchar(4000)",
			[]string{"@p1", "@p2"},
			[]string{nameVal, day},
		)
		return &models.Mock{
			Kind: models.GENERIC,
			Name: fmt.Sprintf("rec-%03d", i),
			Spec: models.MockSpec{
				ReqTimestampMock: recTS.Add(time.Duration(i) * time.Millisecond),
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(pkt)}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: models.String, Data: "row-" + nameVal}},
				}},
			},
		}
	}
	const nMocks = 260
	allMocks := make([]*models.Mock, 0, nMocks)
	for i := 0; i < nMocks; i++ {
		nm := "alice"
		if i%2 == 1 {
			nm = "bob"
		}
		allMocks = append(allMocks, mkMock(i, nm, "2026-12-28"))
	}
	base := &nonExactTestStubDB{mocks: allMocks}
	base.stagedGen.Store(1)
	base.outRev.Store(1)
	db := &loadErrShapeBucketStubDB{nonExactTestStubDB: base, failIdx: -1, gen: 1}

	baseOpts := dynamicval.Options{
		Now:     liveNow,
		AppZone: time.UTC,
	}
	qOpts := integrations.ShapeBucketQueryOpts{
		Now:     liveNow,
		AppZone: time.UTC,
	}

	// Never-recorded "zed" MUST NOT return "alice"'s row through shared fallback.
	zedPkt := buildTestTDSRPC(
		"SELECT val FROM items WHERE name = @p1 AND day = @p2",
		"@p1 nvarchar(4000),@p2 nvarchar(4000)",
		[]string{"@p1", "@p2"},
		[]string{"zed", "2026-12-29"},
	)
	zedLive, ok := ExtractGenericShapeBucketLive([][]byte{zedPkt}, zedPkt, nil, 0)
	if !ok {
		t.Fatal("expected ExtractGenericShapeBucketLive ok=true for zed")
	}
	if handled, won := tryGenericShapeBucketSharedReadFallback(
		context.Background(), db, [][]byte{zedPkt}, zedPkt, zedLive, qOpts, allMocks, baseOpts, "test_fb_zed", nil,
	); handled || won != nil {
		gotName := ""
		if won != nil {
			gotName = won.Name
		}
		t.Fatalf("shared fallback for unrecorded zed MUST NOT return a foreign row, got handled=%v won=%q", handled, gotName)
	}

	// Recorded "alice" with moved date MUST still return an "alice" row.
	alicePkt := buildTestTDSRPC(
		"SELECT val FROM items WHERE name = @p1 AND day = @p2",
		"@p1 nvarchar(4000),@p2 nvarchar(4000)",
		[]string{"@p1", "@p2"},
		[]string{"alice", "2026-12-29"},
	)
	aliceLive, ok := ExtractGenericShapeBucketLive([][]byte{alicePkt}, alicePkt, nil, 0)
	if !ok {
		t.Fatal("expected ExtractGenericShapeBucketLive ok=true for alice")
	}
	handled, won := tryGenericShapeBucketSharedReadFallback(
		context.Background(), db, [][]byte{alicePkt}, alicePkt, aliceLive, qOpts, allMocks, baseOpts, "test_fb_alice", nil,
	)
	if !handled || won == nil || len(won.Spec.GenericResponses) == 0 || won.Spec.GenericResponses[0].Message[0].Data != "row-alice" {
		t.Fatalf("shared fallback for recorded alice MUST return row-alice, got handled=%v won=%v", handled, won)
	}
}
