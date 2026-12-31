package integrations

import (
	"context"
	"fmt"
	"math/rand"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

// shortcutParityPauseStore extends claimGateTestStore with DeliveredFakesReader
// so pause-mode parity tests exercise both InboundOrigin and DeliveredFakes
// through MayServeWithReason and ShapeBucketIndex.ClaimNextOrderedDetailed.
type shortcutParityPauseStore struct {
	*claimGateTestStore
	fakes *mocknoise.DeliveredFakes
}

func (s *shortcutParityPauseStore) DeliveredPIIMaskedFakes() *mocknoise.DeliveredFakes {
	return s.fakes
}

var _ DeliveredFakesReader = (*shortcutParityPauseStore)(nil)

// all28CompositeDelims contains all 27 delimiter bytes from
// dynamicval.isInboundCompositeDelim plus '+' (URL form/query space encoding).
var all28CompositeDelims = []byte{
	':', '/', '_', '-', '.', '=', ' ', '\t', '\r', '\n',
	'?', '&', ';', ',', '"', '\'', '{', '}', '[', ']',
	'(', ')', '<', '>', '|', '#', '@', '+',
}

// runPauseShortcutVsFull runs ShapeBucketIndex.ClaimNextOrderedDetailed twice
// on identical snapshots: once with the whole-shape shortcut
// (ShapeBucketClaimRefusedByGate) and once without it
// (ShapeBucketClaimSkipCaller), asserting exact parity in outcome and winner.
func runPauseShortcutVsFull(
	t *testing.T,
	tag string,
	db MockMemDb,
	kind models.Kind,
	mocks []*models.Mock,
	live []ClearIDEntry,
	extract func(*models.Mock) []ClearIDEntry,
	shapeKeyFn func(*models.Mock) string,
	cfgFor func(*models.Mock) MayServeConfig,
	usePrefProj bool,
	repeatable bool,
	qOpts ShapeBucketQueryOpts,
	qSlots []ShapeBucketSlot,
) (fastRes, fullRes ShapeBucketClaimResult, fastWin, fullWin string, fastLooks, fullLooks int) {
	t.Helper()
	byName := make(map[string]*models.Mock, len(mocks))
	for _, m := range mocks {
		byName[m.Name] = m
	}
	buildIdx := func(suffix string) *ShapeBucketIndex {
		ix, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, ShapeBucketConfig{
			Kind:    kind,
			IsWrite: true,
			Shape:   fmt.Sprintf("p1802-%s-%s", tag, suffix),
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						break
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) ShapeBucketExtracted {
				if !usePrefProj {
					return ShapeBucketExtracted{Flags: ShapeBucketRecOutside}
				}
				return ShapeBucketExtracted{
					Flags: ShapeBucketRecOutside,
					Slots: []ShapeBucketSlot{{FieldName: "tenant", Value: m.Spec.Metadata["tenant"], Class: ShapeBucketSlotUUID}},
				}
			},
		})
		if err != nil || !ix.Complete {
			t.Fatalf("%s build index err=%v complete=%v", tag, err, ix != nil && ix.Complete)
		}
		return ix
	}

	ixFast := buildIdx("fast")
	ixFull := buildIdx("full")
	qFast := ixFast.Query(qSlots, qOpts)
	qFull := ixFull.Query(qSlots, qOpts)
	cOpts := ShapeBucketClaimOpts{RepeatableRead: repeatable, MaxLooks: 64}

	fastSpent := map[string]bool{}
	fullSpent := map[string]bool{}

	var errFast, errFull error
	fastRes, errFast = ixFast.ClaimNextOrderedDetailed(
		context.Background(), qFast.BucketSig, qSlots, qOpts, cOpts, nil,
		func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
			fastLooks++
			cand := byName[name]
			allowed, shapeWide := MayServeWithReason(cfgFor(cand), cand, live)
			if !allowed {
				if shapeWide {
					return ShapeBucketClaimRefusedByGate, nil
				}
				return ShapeBucketClaimSkipCaller, nil
			}
			if repeatable {
				return ShapeBucketClaimWonKeepUnspent, nil
			}
			fastSpent[name] = true
			return ShapeBucketClaimWon, nil
		},
	)
	fullRes, errFull = ixFull.ClaimNextOrderedDetailed(
		context.Background(), qFull.BucketSig, qSlots, qOpts, cOpts, nil,
		func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
			fullLooks++
			cand := byName[name]
			if !MayServe(cfgFor(cand), cand, live) {
				return ShapeBucketClaimSkipCaller, nil
			}
			if repeatable {
				return ShapeBucketClaimWonKeepUnspent, nil
			}
			fullSpent[name] = true
			return ShapeBucketClaimWon, nil
		},
	)
	if errFast != nil || errFull != nil {
		t.Fatalf("%s ClaimNextOrderedDetailed errFast=%v errFull=%v", tag, errFast, errFull)
	}
	if fastRes.Won {
		fastWin = ixFast.RecName(fastRes.RecIdx)
	}
	if fullRes.Won {
		fullWin = ixFull.RecName(fullRes.RecIdx)
	}
	if fastRes.Won != fullRes.Won || fastWin != fullWin || len(fastSpent) != len(fullSpent) {
		t.Fatalf("%s shortcut vs full mismatch: shortcut=(won=%v rec=%q outcome=%d looks=%d) full=(won=%v rec=%q outcome=%d looks=%d)",
			tag, fastRes.Won, fastWin, fastRes.Outcome, fastLooks, fullRes.Won, fullWin, fullRes.Outcome, fullLooks)
	}
	for k := range fastSpent {
		if !fullSpent[k] {
			t.Fatalf("%s spent mismatch: fast=%v full=%v", tag, fastSpent, fullSpent)
		}
	}
	return fastRes, fullRes, fastWin, fullWin, fastLooks, fullLooks
}

// runCandidateScanShortcutVsFull runs a sequential candidate scan over visible
// with the whole-shape shortcut ON vs OFF (works in both open-test and pause
// modes) and asserts identical winning recording or identical refusal.
func runCandidateScanShortcutVsFull(
	t *testing.T,
	tag string,
	visible []*models.Mock,
	live []ClearIDEntry,
	cfgFor func(*models.Mock) MayServeConfig,
) (won bool, winner string, usedWideStop bool) {
	t.Helper()

	fastWon, fastWin := false, ""
	for _, cand := range visible {
		allowed, shapeWide := MayServeWithReason(cfgFor(cand), cand, live)
		if allowed {
			fastWon = true
			fastWin = cand.Name
			break
		}
		if shapeWide {
			usedWideStop = true
			break
		}
	}

	fullWon, fullWin := false, ""
	for _, cand := range visible {
		if MayServe(cfgFor(cand), cand, live) {
			fullWon = true
			fullWin = cand.Name
			break
		}
	}

	if fastWon != fullWon || fastWin != fullWin {
		t.Fatalf("%s candidate-scan parity mismatch: shortcut=(won=%v rec=%q wideStop=%v) full=(won=%v rec=%q)",
			tag, fastWon, fastWin, usedWideStop, fullWon, fullWin)
	}
	return fastWon, fastWin, usedWideStop
}

// TestClaimRefusedByGate_1802_2 pins all five breaking
// runs from delta-pin-one-partB-prior revision.md (S1-S3) and
// design spec (S1-S2), plus controls for
// (clean shapeWide still fires; >256 special values disables shortcut).
func TestClaimRefusedByGate_1802_2(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	kind := models.Kind("Memcached")
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
		{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
	})
	qOpts := ShapeBucketQueryOpts{HasCurPause: true, CurPause: 1, PresentPauseOnly: true}

	// --- Breaking Run 1: delta-pin-one-partB-prior revision.md S1 ---
	// Inbound composite with '-' delimiter and multi-segment '/' span.
	t.Run("1_PinPartB_S1_InboundCompositeDelimAndMultiSegSpan", func(t *testing.T) {
		cases := []struct {
			name    string
			m1Val   string
			m2Val   string
			pairRec string
			pairLiv string
			liveVal string
		}{
			{
				name:    "1a_HyphenDelim_acct_HJD6C1P9Z4",
				m1Val:   "acct-KPL9X2M7Q1",
				m2Val:   "acct-VRT4N8B5W3",
				pairRec: "VRT4N8B5W3",
				pairLiv: "HJD6C1P9Z4",
				liveVal: "acct-HJD6C1P9Z4",
			},
			{
				name:    "1b_MultiSegSlashSpan_v1_orgB_teamB_end",
				m1Val:   "v1/other/team/end",
				m2Val:   "v1/orgA/teamA/end",
				pairRec: "orgA/teamA",
				pairLiv: "orgB/teamB",
				liveVal: "v1/orgB/teamB/end",
			},
		}
		for i, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				m1 := &models.Mock{Kind: kind, Name: "m1", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2 * time.Minute), Metadata: map[string]string{"code": tc.m1Val}}}
				m2 := &models.Mock{Kind: kind, Name: "m2", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2*time.Minute + time.Second), Metadata: map[string]string{"code": tc.m2Val}}}
				m3 := &models.Mock{Kind: kind, Name: "m3", Spec: models.MockSpec{ReqTimestampMock: t0.Add(7 * time.Minute), Metadata: map[string]string{"code": tc.m1Val}}}
				mocks := []*models.Mock{m1, m2, m3}

				inIdx := dynamicval.NewKnownSet()
				inIdx.AddInbound(tc.m2Val)
				inIdx.AddInboundPair(tc.pairRec, tc.pairLiv)
				inIdx.Freeze()

				baseDB := newRAMOnlyEmptyRangerStore(uint64(5100+i), true, time.Time{})
				baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
				db := &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 2, inbound: inIdx}

				extract := func(m *models.Mock) []ClearIDEntry {
					return []ClearIDEntry{{Field: "code", Value: m.Spec.Metadata["code"]}}
				}
				shapeKeyFn := func(*models.Mock) string { return "shape:pinB-s1-" + tc.name }
				live := []ClearIDEntry{{Field: "code", Value: tc.liveVal}}
				cfgFor := func(*models.Mock) MayServeConfig {
					return MayServeConfig{DB: db, Kind: kind, ShapeMocks: mocks, ShapeKey: shapeKeyFn, Extract: extract}
				}

				_, _, fastWin, _, _, _ := runPauseShortcutVsFull(
					t, tc.name, db, kind, mocks, live, extract, shapeKeyFn, cfgFor, false, false, qOpts, nil,
				)
				if fastWin != "m2" {
					t.Fatalf("%s: want winner %q, got %q", tc.name, "m2", fastWin)
				}
			})
		}
	})

	// --- Breaking Run 2: delta-pin-one-partB-prior revision.md S2 + a ---
	// Embedded delivered fake with fakes.HasAny() == true:
	// (2a-2c) exact mirror S2 scenario asserting shortcut == full parity;
	// (2d-2f) plain-substring delivered fake (no word boundary, raw/upper/URL-encoded)
	// asserting shapeWide == false when l.fakes.HasAny() == true.
	t.Run("2_PinPartB_S2_EmbeddedDeliveredFakeWithHasAny", func(t *testing.T) {
		parityVariants := []struct {
			name    string
			liveVal string
		}{
			{name: "2a_MirrorS2_RawEmbeddedFakeParity", liveVal: "user:alice@example.com:v2"},
			{name: "2b_MirrorS2_URLEncodedEmbeddedFakeParity", liveVal: "user:alice%40example.com:v2"},
			{name: "2c_MirrorS2_UpperCaseEmbeddedFakeParity", liveVal: "user:ALICE@EXAMPLE.COM:v2"},
		}
		for i, tc := range parityVariants {
			t.Run(tc.name, func(t *testing.T) {
				m1 := &models.Mock{Kind: kind, Name: "m1", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2 * time.Minute), Metadata: map[string]string{"tag": "user:other@corp.org:v1"}}}
				m2 := &models.Mock{Kind: kind, Name: "m2", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2*time.Minute + time.Second), Metadata: map[string]string{"tag": "user:real@example.com:v2"}}}
				m3 := &models.Mock{Kind: kind, Name: "m3", Spec: models.MockSpec{ReqTimestampMock: t0.Add(7 * time.Minute), Metadata: map[string]string{"tag": "user:other@corp.org:v1"}}}
				mocks := []*models.Mock{m1, m2, m3}

				inIdx := dynamicval.NewKnownSet()
				inIdx.AddInbound("user:real@example.com:v2")
				inIdx.Freeze()

				fakes := mocknoise.NewDeliveredFakes()
				fakes.AddEntry(mocknoise.DeliveredFakeEntry{Literals: []string{"alice@example.com"}})

				baseDB := newRAMOnlyEmptyRangerStore(uint64(5200+i), true, time.Time{})
				baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
				db := &shortcutParityPauseStore{
					claimGateTestStore: &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 2, inbound: inIdx},
					fakes:              fakes,
				}

				extract := func(m *models.Mock) []ClearIDEntry {
					return []ClearIDEntry{{Field: "tag", Value: m.Spec.Metadata["tag"]}}
				}
				shapeKeyFn := func(*models.Mock) string { return "shape:pinB-s2-" + tc.name }
				live := []ClearIDEntry{{Field: "tag", Value: tc.liveVal}}
				cfgFor := func(*models.Mock) MayServeConfig {
					return MayServeConfig{DB: db, Kind: kind, ShapeMocks: mocks, ShapeKey: shapeKeyFn, Extract: extract}
				}

				fastRes, _, _, _, _, _ := runPauseShortcutVsFull(
					t, tc.name, db, kind, mocks, live, extract, shapeKeyFn, cfgFor, false, false, qOpts, nil,
				)
				if !fastRes.Won {
					t.Fatalf("%s: expected call carrying delivered fake to be served", tc.name)
				}
			})
		}

		// Plain-substring delivered fake without word boundaries:
		// ContainsLiveFake returns false, so on BASE b4e1c0e3 the inverted
		// !l.fakes.HasAny() guard skips IsDeliveredFake and wrongly sets
		// shapeWide=true. Under a (plain substring raw/lower/URL-decoded),
		// shapeWide MUST be false.
		substrVariants := []struct {
			name    string
			liveVal string
		}{
			{name: "2d_PlainSubstringFakeRaw", liveVal: "pfxmyfake123456sfx"},
			{name: "2e_PlainSubstringFakeUpper", liveVal: "pfxMYFAKE123456sfx"},
			{name: "2f_PlainSubstringFakeURLEncoded", liveVal: "pfxmyfake%3123456sfx"},
		}
		for i, tc := range substrVariants {
			t.Run(tc.name, func(t *testing.T) {
				m1 := &models.Mock{Kind: kind, Name: "m1", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2 * time.Minute), Metadata: map[string]string{"tag": "otherval-a"}}}
				m2 := &models.Mock{Kind: kind, Name: "m2", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2*time.Minute + time.Second), Metadata: map[string]string{"tag": "otherval-b"}}}
				m3 := &models.Mock{Kind: kind, Name: "m3", Spec: models.MockSpec{ReqTimestampMock: t0.Add(7 * time.Minute), Metadata: map[string]string{"tag": "otherval-a"}}}
				mocks := []*models.Mock{m1, m2, m3}

				fakes := mocknoise.NewDeliveredFakes()
				fakes.AddEntry(mocknoise.DeliveredFakeEntry{Literals: []string{"myfake123456"}})

				baseDB := newRAMOnlyEmptyRangerStore(uint64(5250+i), true, time.Time{})
				baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
				db := &shortcutParityPauseStore{
					claimGateTestStore: &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 2},
					fakes:              fakes,
				}

				extract := func(m *models.Mock) []ClearIDEntry {
					return []ClearIDEntry{{Field: "tag", Value: m.Spec.Metadata["tag"]}}
				}
				shapeKeyFn := func(*models.Mock) string { return "shape:pinB-s2-sub-" + tc.name }
				live := []ClearIDEntry{{Field: "tag", Value: tc.liveVal}}
				cfg := MayServeConfig{DB: db, Kind: kind, ShapeMocks: mocks, ShapeKey: shapeKeyFn, Extract: extract}

				allowed, shapeWide := MayServeWithReason(cfg, m1, live)
				if allowed || shapeWide {
					t.Fatalf("%s: liveVal %q contains delivered fake substring; want (allowed=false, shapeWide=false), got (allowed=%v, shapeWide=%v)",
						tc.name, tc.liveVal, allowed, shapeWide)
				}
			})
		}
	})

	// --- Breaking Run 3: delta-pin-one-partB-prior revision.md S3 ---
	// Open test with BareReceiptWrite=true and edge-skewed own mocks where
	// barePauseShouldRefuse=false allows pause candidate p2 while own1 refuses.
	t.Run("3_PinPartB_S3_OpenTestBareReceiptWriteEdgeSkew", func(t *testing.T) {
		s3Sched := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "test-0", Start: t0, End: t0.Add(time.Minute)},
			{TestCase: "test-1", Start: t0.Add(6 * time.Minute), End: t0.Add(7 * time.Minute)},
			{TestCase: "test-2", Start: t0.Add(12 * time.Minute), End: t0.Add(13 * time.Minute)},
		})
		mkS3 := func(name string, ts time.Time, jobRef, state string) *models.Mock {
			return &models.Mock{
				Kind: kind,
				Name: name,
				Spec: models.MockSpec{
					ReqTimestampMock: ts,
					Metadata:         map[string]string{"job_ref": jobRef, "state": state},
				},
			}
		}
		p0 := mkS3("p0", t0.Add(2*time.Minute), "job-4711", "s0")
		p2 := mkS3("p2", t0.Add(2*time.Minute+time.Second), "job-4713", "queued")
		own1 := mkS3("own1", t0.Add(12*time.Minute-50*time.Microsecond), "job-4711", "s1")
		own2 := mkS3("own2", t0.Add(12*time.Minute-40*time.Microsecond), "job-4711", "s2")
		own3 := mkS3("own3", t0.Add(12*time.Minute+time.Second), "job-4712", "queued")

		allMocks := []*models.Mock{p0, p2, own1, own2, own3}
		ownMocks := []*models.Mock{own1, own2, own3}
		visible := []*models.Mock{own1, own2, own3, p0, p2}

		baseOpen := newMayServeTestStore(5301, allMocks, ownMocks, t0.Add(12*time.Minute), t0.Add(13*time.Minute), nil)
		baseOpen.mapped = map[string]bool{}
		baseOpen.outsideMock = map[string]bool{"p0": true, "p2": true}
		db := &openTestWithSchedStore{mayServeTestStore: baseOpen, sched: s3Sched}

		extract := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{
				{Field: "job_ref", Value: m.Spec.Metadata["job_ref"]},
				{Field: "state", Value: m.Spec.Metadata["state"]},
			}
		}
		shapeKeyFn := func(*models.Mock) string { return "shape:pinB-s3" }
		live := []ClearIDEntry{{Field: "job_ref", Value: "job-9999"}, {Field: "state", Value: "queued"}}
		cfgFor := func(*models.Mock) MayServeConfig {
			return MayServeConfig{
				DB:               db,
				Kind:             kind,
				ShapeMocks:       allMocks,
				ShapeKey:         shapeKeyFn,
				Extract:          extract,
				BareReceiptWrite: true,
			}
		}

		if !MayServe(cfgFor(p2), p2, live) {
			t.Fatalf("precondition failed: expected pause candidate p2 to be allowed during open test")
		}
		won, winner, _ := runCandidateScanShortcutVsFull(t, "pinB-s3", visible, live, cfgFor)
		if !won || winner != "p2" {
			t.Fatalf("pinB-s3: want won=true winner=%q, got won=%v winner=%q", "p2", won, winner)
		}
	})

	// --- Breaking Run 4: design spec S1 ---
	// Multi-segment inbound tokens: URL-path UUID, colon+dashed order ID,
	// colon+email, and hyphen-prefixed UUID (4d also fails on b4e1c0e3;
	// 4a-4c regressed on 781e1a2a).
	t.Run("4_HelperR5_S1_MultiSegmentInboundUUIDOrderEmail", func(t *testing.T) {
		const (
			u1 = "11111111-1111-1111-1111-111111111111"
			u2 = "22222222-2222-2222-2222-222222222222"
			u3 = "33333333-3333-3333-3333-333333333333"
			u4 = "44444444-4444-4444-4444-444444444444"
		)
		cases := []struct {
			name    string
			m1Val   string
			m4Val   string
			m3Val   string
			pairRec string
			pairLiv string
			liveVal string
		}{
			{
				name:    "4a_URLPathUUID",
				m1Val:   "path/" + u1,
				m4Val:   "path/" + u2,
				m3Val:   "path/" + u3,
				pairRec: u3,
				pairLiv: u4,
				liveVal: "path/" + u4,
			},
			{
				name:    "4b_ColonDashedOrder",
				m1Val:   "cust-a",
				m4Val:   "cust-b",
				m3Val:   "order:ORD-100001",
				pairRec: "ORD-100001",
				pairLiv: "ORD-200002",
				liveVal: "order:ORD-200002",
			},
			{
				name:    "4c_ColonEmail",
				m1Val:   "cust-a",
				m4Val:   "cust-b",
				m3Val:   "user:alice@example.com",
				pairRec: "alice@example.com",
				pairLiv: "bob@example.com",
				liveVal: "user:bob@example.com",
			},
			{
				name:    "4d_HyphenPrefixedUUID",
				m1Val:   "cust-" + u1,
				m4Val:   "cust-" + u2,
				m3Val:   "cust-" + u3,
				pairRec: u3,
				pairLiv: u4,
				liveVal: "cust-" + u4,
			},
		}
		for i, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				m1 := &models.Mock{Kind: kind, Name: "m1", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2 * time.Minute), Metadata: map[string]string{"customer": tc.m1Val}}}
				m2 := &models.Mock{Kind: kind, Name: "m2", Spec: models.MockSpec{ReqTimestampMock: t0.Add(7 * time.Minute), Metadata: map[string]string{"customer": tc.m1Val}}}
				m3 := &models.Mock{Kind: kind, Name: "m3", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2*time.Minute + time.Second), Metadata: map[string]string{"customer": tc.m3Val}}}
				m4 := &models.Mock{Kind: kind, Name: "m4", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2*time.Minute + 2*time.Second), Metadata: map[string]string{"customer": tc.m4Val}}}
				mocks := []*models.Mock{m1, m2, m3, m4}

				inIdx := dynamicval.NewKnownSet()
				inIdx.AddInbound(tc.m3Val)
				inIdx.AddInboundPair(tc.pairRec, tc.pairLiv)
				inIdx.Freeze()

				baseDB := newRAMOnlyEmptyRangerStore(uint64(5400+i), true, time.Time{})
				baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
				db := &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 2, inbound: inIdx}

				extract := func(m *models.Mock) []ClearIDEntry {
					return []ClearIDEntry{{Field: "customer", Value: m.Spec.Metadata["customer"]}}
				}
				shapeKeyFn := func(*models.Mock) string { return "shape:helperR5-s1-" + tc.name }
				live := []ClearIDEntry{{Field: "customer", Value: tc.liveVal}}
				cfgFor := func(*models.Mock) MayServeConfig {
					return MayServeConfig{DB: db, Kind: kind, ShapeMocks: mocks, ShapeKey: shapeKeyFn, Extract: extract}
				}

				_, _, fastWin, _, _, _ := runPauseShortcutVsFull(
					t, tc.name, db, kind, mocks, live, extract, shapeKeyFn, cfgFor, false, false, qOpts, nil,
				)
				if fastWin != "m3" {
					t.Fatalf("%s: want winner %q, got %q", tc.name, "m3", fastWin)
				}
			})
		}
	})

	// --- Breaking Run 5: design spec S2 ---
	// Mixed anchored literal + non-literal regex in Mock.Noise, cut-off
	// keployPIIFields, and unknown stamp.
	t.Run("5_HelperR5_S2_MixedNoiseCutOffFieldsAndUnknownStamp", func(t *testing.T) {
		cases := []struct {
			name  string
			meta  map[string]string
			noise []string
		}{
			{
				name: "5a_MixedAnchoredLiteralAndWildcard",
				meta: map[string]string{
					"customer":        "secret-cust-b",
					"email":           "c@x.test",
					"keployPIINoise":  "1",
					"keployRedaction": "v1",
					"keployPIIFields": "email: email, and more",
				},
				noise: []string{`^c@x\.test$`, `^secret-.*$`},
			},
			{
				name: "5b_MixedAnchoredLiteralAndCaptureGroup",
				meta: map[string]string{
					"customer":        "secret-cust-b",
					"email":           "c@x.test",
					"keployPIINoise":  "1",
					"keployRedaction": "v1",
					"keployPIIFields": "email: email, and more",
				},
				noise: []string{`^c@x\.test$`, `^(.*)$`},
			},
			{
				name: "5c_MixedAnchoredLiteralAndEscapedDollar",
				meta: map[string]string{
					"customer":        "secret-cust-b",
					"email":           "c@x.test",
					"keployPIINoise":  "1",
					"keployRedaction": "v1",
					"keployPIIFields": "email: email, and more",
				},
				noise: []string{`^c@x\.test$`, `^secret-cust-b\$`},
			},
			{
				name: "5d_PrefixOnlyTruncatedPIIFields",
				meta: map[string]string{
					"customer":        "secret-cust-b",
					"email":           "c@x.test",
					"keployPIIFields": "email: body.",
				},
			},
			{
				name: "5e_UnknownMaskStamp",
				meta: map[string]string{
					"customer":  "secret-cust-b",
					"email":     "c@x.test",
					"keployPII": "v2-custom",
				},
			},
		}
		for i, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				m1 := &models.Mock{Kind: kind, Name: "m1", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2 * time.Minute), Metadata: map[string]string{"customer": "cust-a", "email": "a@x.test"}}}
				m2 := &models.Mock{Kind: kind, Name: "m2", Spec: models.MockSpec{ReqTimestampMock: t0.Add(7 * time.Minute), Metadata: map[string]string{"customer": "cust-a", "email": "b@x.test"}}}
				m3 := &models.Mock{Kind: kind, Name: "m3", Noise: tc.noise, Spec: models.MockSpec{ReqTimestampMock: t0.Add(2*time.Minute + time.Second), Metadata: tc.meta}}
				mocks := []*models.Mock{m1, m2, m3}

				baseDB := newRAMOnlyEmptyRangerStore(uint64(5500+i), true, time.Time{})
				baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
				db := &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 2}

				extract := func(m *models.Mock) []ClearIDEntry {
					return []ClearIDEntry{
						{Field: "customer", Value: m.Spec.Metadata["customer"]},
						{Field: "email", Value: m.Spec.Metadata["email"]},
					}
				}
				shapeKeyFn := func(*models.Mock) string { return "shape:helperR5-s2-" + tc.name }
				live := []ClearIDEntry{{Field: "customer", Value: "secret-cust-live"}, {Field: "email", Value: "a@x.test"}}
				cfg := MayServeConfig{DB: db, Kind: kind, ShapeMocks: mocks, ShapeKey: shapeKeyFn, Extract: extract}

				allowed, shapeWide := MayServeWithReason(cfg, m1, live)
				if allowed || shapeWide {
					t.Fatalf("%s: want (allowed=false, shapeWide=false) on m1 because m3 has non-literal noise / truncated fields / unknown stamp; got (allowed=%v, shapeWide=%v)",
						tc.name, allowed, shapeWide)
				}
			})
		}
	})

	// --- Control 1: Clean shape with nothing special MUST still take shortcut ---
	t.Run("Control_CleanShapeWideStillFires", func(t *testing.T) {
		m1 := &models.Mock{Kind: kind, Name: "m1", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2 * time.Minute), Metadata: map[string]string{"customer": "cust-a"}}}
		m2 := &models.Mock{Kind: kind, Name: "m2", Spec: models.MockSpec{ReqTimestampMock: t0.Add(7 * time.Minute), Metadata: map[string]string{"customer": "cust-a"}}}
		m3 := &models.Mock{Kind: kind, Name: "m3", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2*time.Minute + time.Second), Metadata: map[string]string{"customer": "cust-b"}}}
		mocks := []*models.Mock{m1, m2, m3}

		baseDB := newRAMOnlyEmptyRangerStore(5601, true, time.Time{})
		baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
		db := &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 2}

		extract := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{{Field: "customer", Value: m.Spec.Metadata["customer"]}}
		}
		shapeKeyFn := func(*models.Mock) string { return "shape:ctrl-clean" }
		live := []ClearIDEntry{{Field: "customer", Value: "cust-stranger"}}
		cfgFor := func(*models.Mock) MayServeConfig {
			return MayServeConfig{DB: db, Kind: kind, ShapeMocks: mocks, ShapeKey: shapeKeyFn, Extract: extract}
		}

		fastRes, _, _, _, fastLooks, _ := runPauseShortcutVsFull(
			t, "ctrl-clean", db, kind, mocks, live, extract, shapeKeyFn, cfgFor, false, false, qOpts, nil,
		)
		if fastRes.Outcome != ShapeBucketClaimOutcomeRefused || fastLooks != 1 {
			t.Fatalf("ctrl-clean: expected shortcut to stop in 1 look with OutcomeRefused; got outcome=%d looks=%d", fastRes.Outcome, fastLooks)
		}
	})

	// --- Control 2: >256 non-weak special values disables shortcut ---
	t.Run("Control_Over256SpecialValuesDisablesShortcut", func(t *testing.T) {
		m1 := &models.Mock{Kind: kind, Name: "m1", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2 * time.Minute), Metadata: map[string]string{"customer": "cust-a"}}}
		m2 := &models.Mock{Kind: kind, Name: "m2", Spec: models.MockSpec{ReqTimestampMock: t0.Add(7 * time.Minute), Metadata: map[string]string{"customer": "cust-a"}}}
		m3 := &models.Mock{Kind: kind, Name: "m3", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2*time.Minute + time.Second), Metadata: map[string]string{"customer": "cust-b"}}}
		mocks := []*models.Mock{m1, m2, m3}

		inIdx := dynamicval.NewKnownSet()
		for i := 0; i < 260; i++ {
			recTok := fmt.Sprintf("REC-%06d-TOKEN", i)
			livTok := fmt.Sprintf("LIV-%06d-TOKEN", i)
			inIdx.AddInbound(recTok)
			inIdx.AddInboundPair(recTok, livTok)
		}
		inIdx.Freeze()

		baseDB := newRAMOnlyEmptyRangerStore(5602, true, time.Time{})
		baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
		db := &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 2, inbound: inIdx}

		extract := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{{Field: "customer", Value: m.Spec.Metadata["customer"]}}
		}
		shapeKeyFn := func(*models.Mock) string { return "shape:ctrl-over256" }
		live := []ClearIDEntry{{Field: "customer", Value: "cust-stranger"}}
		cfg := MayServeConfig{DB: db, Kind: kind, ShapeMocks: mocks, ShapeKey: shapeKeyFn, Extract: extract}

		allowed, shapeWide := MayServeWithReason(cfg, m1, live)
		if allowed || shapeWide {
			t.Fatalf("ctrl-over256: >256 non-weak inbound values must disable shortcut (want allowed=false shapeWide=false, got allowed=%v shapeWide=%v)",
				allowed, shapeWide)
		}
	})
}

// TestClaimRefusedByGate_ShortcutParity500Rounds_1802_2 runs 500 randomized
// rounds (x2 candidate orders = 1000 checks) gluing values from inbound pairs,
// delivered fakes, and ALL 28 delimiters across open-test (including edge-skewed
// own mocks + pause siblings) and pause modes, with BareReceiptWrite on and off.
// In every round and order, with-shortcut and without-shortcut MUST produce the
// exact same winning recording or the exact same refusal.
func TestClaimRefusedByGate_ShortcutParity500Rounds_1802_2(t *testing.T) {
	rng := rand.New(rand.NewSource(202612301802))
	now := time.Now().UTC()
	t0 := now.Add(-30 * time.Minute)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-0", Start: t0, End: t0.Add(time.Minute)},
		{TestCase: "test-1", Start: t0.Add(6 * time.Minute), End: t0.Add(7 * time.Minute)},
		{TestCase: "test-2", Start: t0.Add(12 * time.Minute), End: t0.Add(13 * time.Minute)},
	})
	kind := models.Kind("Memcached")

	prefixes := []string{"acct", "path", "user", "order", "v1/org", "job", "pfx"}
	suffixes := []string{"", "v2", "end", "json", "tail/x", "ok"}
	baseWords := []string{"cust-alpha", "cust-beta", "cust-gamma", "acct-KPL9X2M7Q1"}
	inboundSeeds := [][2]string{
		{"VRT4N8B5W3", "HJD6C1P9Z4"},
		{"ORD-100001", "ORD-200002"},
		{"33333333-3333-3333-3333-333333333333", "44444444-4444-4444-4444-444444444444"},
		{"orgA/teamA", "orgB/teamB"},
		{"alice@example.com", "bob@example.com"},
		{"item_100.json", "item_200.json"},
	}
	fakeSeeds := [][2]string{
		{"real@example.com", "alice@example.com"},
		{"real-tok-8812", "fake-tok-7741"},
		{"orig.user@corp.io", "mask.user@corp.io"},
	}

	glueWithDelim := func(delim byte, pfx, core, sfx string) string {
		var b strings.Builder
		if pfx != "" {
			b.WriteString(pfx)
			b.WriteByte(delim)
		}
		b.WriteString(core)
		if sfx != "" {
			b.WriteByte(delim)
			b.WriteString(sfx)
		}
		return b.String()
	}

	const numRounds = 500
	delimHit := make([]bool, len(all28CompositeDelims))
	openChecks := 0
	pauseChecks := 0
	bareTrueChecks := 0
	wideStops := 0
	fullWins := 0

	for round := 0; round < numRounds; round++ {
		dIdx := round % len(all28CompositeDelims)
		delim := all28CompositeDelims[dIdx]
		delimHit[dIdx] = true

		// Independent dimensions so all 4 specialKinds run in BOTH open & pause
		// modes and across BareReceiptWrite=false/true/mixed.
		specialKind := round % 4     // 0=inbound composite, 1=embedded fake, 2=edge-skew job, 3=clean stranger
		openMode := (round/4)%2 == 0 // 250 open-test rounds + 250 pause rounds
		bareMode := (round / 8) % 3  // 0=false, 1=true, 2=mixed per-candidate
		useEdgeSkew := openMode && (specialKind == 2 || rng.Intn(3) == 0)
		useInbound := specialKind == 0 || rng.Intn(3) == 0
		useFakes := specialKind == 1 || rng.Intn(4) == 0
		useMixedNoise := rng.Intn(6) == 0
		useTruncatedPII := rng.Intn(7) == 0
		usePrefProj := rng.Intn(2) == 0
		repeatable := rng.Intn(3) == 0
		transformLive := rng.Intn(4) // 0=raw, 1=upper, 2=lower, 3=url-encoded core

		pfx := prefixes[rng.Intn(len(prefixes))]
		sfx := suffixes[rng.Intn(len(suffixes))]
		repeatVal := baseWords[rng.Intn(len(baseWords))]
		if useEdgeSkew {
			repeatVal = fmt.Sprintf("job-%04d", 4711+(round%5))
		}

		inSeed := inboundSeeds[rng.Intn(len(inboundSeeds))]
		fkSeed := fakeSeeds[rng.Intn(len(fakeSeeds))]

		var recSpecial, liveCore string
		switch specialKind {
		case 0:
			recSpecial = glueWithDelim(delim, pfx, inSeed[0], sfx)
			liveCore = inSeed[1]
		case 1:
			recSpecial = glueWithDelim(delim, pfx, fkSeed[0], sfx)
			liveCore = fkSeed[1]
		case 2:
			recSpecial = fmt.Sprintf("job-%04d", 4720+(round%15))
			liveCore = fmt.Sprintf("job-%04d", 9000+round)
		default:
			recSpecial = baseWords[rng.Intn(len(baseWords))]
			liveCore = fmt.Sprintf("stranger-%d", round)
		}

		liveVal := liveCore
		if specialKind == 0 || specialKind == 1 {
			core := liveCore
			// Keep exact-case raw on >=50% of inbound rounds so dynamicval's
			// IsInboundPair directly matches the composite candidate, while
			// still exercising case-folded and URL-encoded forms.
			if specialKind == 1 || transformLive != 0 {
				switch transformLive {
				case 1:
					if specialKind == 1 {
						core = strings.ToUpper(core)
					}
				case 2:
					if specialKind == 1 {
						core = strings.ToLower(core)
					}
				case 3:
					if specialKind == 1 {
						core = url.QueryEscape(core)
					}
				}
			}
			liveVal = glueWithDelim(delim, pfx, core, sfx)
		}

		mkMock := func(name string, ts time.Time, val, state string) *models.Mock {
			return &models.Mock{
				Kind: kind,
				Name: name,
				Spec: models.MockSpec{
					ReqTimestampMock: ts,
					Metadata: map[string]string{
						"tenant": "T-1",
						"val":    val,
						"state":  state,
					},
				},
			}
		}

		var baseMocks []*models.Mock
		var ownMocks []*models.Mock
		outsideNames := map[string]bool{}

		p0aState, p1aState := "queued", "queued"
		if useEdgeSkew {
			p0aState, p1aState = "s0", "s3"
		}
		p0a := mkMock(fmt.Sprintf("r%d-p0-0", round), t0.Add(2*time.Minute), repeatVal, p0aState)
		p0b := mkMock(fmt.Sprintf("r%d-p0-1", round), t0.Add(2*time.Minute+time.Second), recSpecial, "queued")
		p1a := mkMock(fmt.Sprintf("r%d-p1-0", round), t0.Add(8*time.Minute), repeatVal, p1aState)
		outsideNames[p0a.Name] = true
		outsideNames[p0b.Name] = true
		outsideNames[p1a.Name] = true

		if useMixedNoise {
			p0b.Spec.Metadata["keployPIINoise"] = "1"
			p0b.Spec.Metadata["keployRedaction"] = "v1"
			p0b.Noise = []string{`^` + regexp.QuoteMeta(repeatVal) + `$`, `^` + regexp.QuoteMeta(pfx) + `.*$`}
		}
		if useTruncatedPII {
			p0b.Spec.Metadata["keployPIIFields"] = "email: body."
		}

		baseMocks = append(baseMocks, p0a, p0b, p1a)

		if openMode {
			ownTS1 := t0.Add(12*time.Minute + time.Second)
			ownTS2 := t0.Add(12*time.Minute + 2*time.Second)
			s1State, s2State := "queued", "queued"
			if useEdgeSkew {
				ownTS1 = t0.Add(12*time.Minute - 50*time.Microsecond)
				ownTS2 = t0.Add(12*time.Minute - 40*time.Microsecond)
				s1State, s2State = "s1", "s2"
			}
			o1 := mkMock(fmt.Sprintf("r%d-own-0", round), ownTS1, repeatVal, s1State)
			o2 := mkMock(fmt.Sprintf("r%d-own-1", round), ownTS2, repeatVal, s2State)
			o3 := mkMock(fmt.Sprintf("r%d-own-2", round), t0.Add(12*time.Minute+3*time.Second), recSpecial, "queued")
			ownMocks = []*models.Mock{o1, o2, o3}
			baseMocks = append(baseMocks, o1, o2, o3)
		}

		var inIdx *dynamicval.KnownSet
		if useInbound {
			inIdx = dynamicval.NewKnownSet()
			inIdx.AddInbound(recSpecial)
			inIdx.AddInboundPair(inSeed[0], inSeed[1])
			inIdx.Freeze()
		}

		var fakes *mocknoise.DeliveredFakes
		if useFakes {
			fakes = mocknoise.NewDeliveredFakes()
			fakes.AddEntry(mocknoise.DeliveredFakeEntry{Literals: []string{fkSeed[1]}})
		}

		extract := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{
				{Field: "tenant", Value: m.Spec.Metadata["tenant"]},
				{Field: "val", Value: m.Spec.Metadata["val"]},
				{Field: "state", Value: m.Spec.Metadata["state"]},
			}
		}
		shapeKeyFn := func(*models.Mock) string { return fmt.Sprintf("shape:p1802-r%d", round) }
		live := []ClearIDEntry{
			{Field: "tenant", Value: "T-1"},
			{Field: "val", Value: liveVal},
			{Field: "state", Value: "queued"},
		}

		for order := 0; order < 2; order++ {
			mocks := make([]*models.Mock, len(baseMocks))
			copy(mocks, baseMocks)
			if order == 1 {
				for i, j := 0, len(mocks)-1; i < j; i, j = i+1, j-1 {
					mocks[i], mocks[j] = mocks[j], mocks[i]
				}
			}

			var db MockMemDb
			var visible []*models.Mock
			if openMode {
				openChecks++
				baseOpen := newMayServeTestStore(
					uint64(60000+round*2+order), mocks, ownMocks,
					t0.Add(12*time.Minute), t0.Add(13*time.Minute), fakes,
				)
				baseOpen.mapped = map[string]bool{}
				baseOpen.outsideMock = outsideNames
				if inIdx != nil {
					db = &openTestSchedInboundStore{
						openTestWithSchedStore: &openTestWithSchedStore{mayServeTestStore: baseOpen, sched: sched},
						inbound:                inIdx,
					}
				} else {
					db = &openTestWithSchedStore{mayServeTestStore: baseOpen, sched: sched}
				}
				// Try own-test mocks first (in order=0) and pause mocks first (in order=1).
				if order == 0 {
					visible = append(append([]*models.Mock(nil), ownMocks...), p0a, p0b, p1a)
				} else {
					visible = mocks
				}
			} else {
				pauseChecks++
				baseDB := newRAMOnlyEmptyRangerStore(uint64(70000+round*2+order), true, time.Time{})
				baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
				db = &shortcutParityPauseStore{
					claimGateTestStore: &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 2, inbound: inIdx},
					fakes:              fakes,
				}
				for _, m := range mocks {
					if m.Spec.ReqTimestampMock.Before(t0.Add(6 * time.Minute)) {
						visible = append(visible, m)
					}
				}
			}

			isBareFor := func(m *models.Mock) bool {
				switch bareMode {
				case 1:
					return true
				case 2:
					return len(m.Name) > 0 && (m.Name[len(m.Name)-1]-'0')%2 == 1
				default:
					return false
				}
			}
			if bareMode != 0 {
				bareTrueChecks++
			}
			cfgFor := func(m *models.Mock) MayServeConfig {
				return MayServeConfig{
					DB:               db,
					Kind:             kind,
					ShapeMocks:       mocks,
					ShapeKey:         shapeKeyFn,
					Extract:          extract,
					BareReceiptWrite: isBareFor(m),
				}
			}

			tag := fmt.Sprintf("r%d-o%d-open%v-bare%d-d%d-sk%d", round, order, openMode, bareMode, dIdx, specialKind)
			won, _, wideStop := runCandidateScanShortcutVsFull(t, tag, visible, live, cfgFor)
			if wideStop {
				wideStops++
			}
			if won {
				fullWins++
			}

			if !openMode {
				var qSlots []ShapeBucketSlot
				if usePrefProj {
					qSlots = []ShapeBucketSlot{{FieldName: "tenant", Value: "T-1", Class: ShapeBucketSlotUUID}}
				}
				qOpts := ShapeBucketQueryOpts{HasCurPause: true, CurPause: 1, PresentPauseOnly: true}
				runPauseShortcutVsFull(
					t, tag, db, kind, mocks, live, extract, shapeKeyFn, cfgFor, usePrefProj, repeatable, qOpts, qSlots,
				)
			}
		}
	}

	for i, hit := range delimHit {
		if !hit {
			t.Fatalf("delimiter index %d (%q) was never exercised", i, all28CompositeDelims[i])
		}
	}
	t.Logf("complete: rounds=%d checks=%d open=%d pause=%d bareTrue=%d delims=%d/%d wideStops=%d wins=%d",
		numRounds, numRounds*2, openChecks, pauseChecks, bareTrueChecks, len(all28CompositeDelims), len(all28CompositeDelims), wideStops, fullWins)
}
