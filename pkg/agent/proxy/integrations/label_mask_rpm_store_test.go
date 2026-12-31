package integrations

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

type rpmStoreRecordedDB struct {
	MockMemDb
	mocks []*models.Mock
	kind  models.Kind
}

func (d *rpmStoreRecordedDB) GetFilteredMocks() ([]*models.Mock, error)   { return nil, nil }
func (d *rpmStoreRecordedDB) GetUnFilteredMocks() ([]*models.Mock, error) { return d.mocks, nil }
func (d *rpmStoreRecordedDB) UpdateUnFilteredMock(_, _ *models.Mock) bool { return false }
func (d *rpmStoreRecordedDB) DeleteFilteredMock(_ models.Mock) bool       { return false }
func (d *rpmStoreRecordedDB) DeleteUnFilteredMock(_ models.Mock) bool     { return false }

func (d *rpmStoreRecordedDB) RangeRecordedSet(kind models.Kind, fn func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if kind != "" && kind != d.kind {
		return true, nil
	}
	for _, m := range d.mocks {
		mm := m
		if !fn(mm.Name, func() (*models.Mock, error) { return mm, nil }) {
			break
		}
	}
	return true, nil
}

// TestWholeShapeBuild_SharedLabelMaskMatcher_30kThreeLabels verifies that
// building whole-shape summaries over 30,000 masked recordings carrying 3
// distinct keployPIIFields label lists (with unique per-mock keployPII hashes
// and unique anchored Mock.Noise email patterns) constructs EXACTLY 3
// RequestPlaceMatcher instances (one per distinct full label list) and keeps
// per-mock allocation overhead minimal.
func TestWholeShapeBuild_SharedLabelMaskMatcher_30kThreeLabels(t *testing.T) {
	const totalMocks = 30000
	kind := models.Kind("SQS")
	baseTime := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	labelLists := []string{
		"email: request.body.MessageBody",
		"email: sqs.body.email,phone: sqs.body.phone",
		"email: sqs",
	}

	makeMocks := func(masked bool) ([]*models.Mock, map[*models.Mock][]ClearIDEntry) {
		mocks := make([]*models.Mock, totalMocks)
		entries := make(map[*models.Mock][]ClearIDEntry, totalMocks)
		for i := 0; i < totalMocks; i++ {
			reqUUID := fmt.Sprintf("11111111-2222-4333-8444-%012d", i+1)
			custUUID := fmt.Sprintf("aaaaaaaa-bbbb-4ccc-8ddd-%012d", (i%200)+1)
			mail := fmt.Sprintf("u%06d-mask@shop-mail.com", i+1)
			m := &models.Mock{
				Kind: kind,
				Name: fmt.Sprintf("mock-%d", i+1),
				Spec: models.MockSpec{
					ReqTimestampMock: baseTime.Add(time.Duration(i) * time.Millisecond),
				},
			}
			if masked {
				m.Spec.Metadata = map[string]string{
					"keployPII":       fmt.Sprintf("v1:%016x", i+1),
					"keployPIIFields": labelLists[i%len(labelLists)],
				}
				m.Noise = []string{fmt.Sprintf("^u%06d-mask@shop-mail\\.com$", i+1)}
			}
			mocks[i] = m
			entries[m] = []ClearIDEntry{
				{Field: "body.request_id", Value: reqUUID},
				{Field: "body.customer_id", Value: custUUID},
				{Field: "body.email", Value: mail},
				{Field: "body.status", Value: "open"},
				{Field: "body.warehouse", Value: "wh-1"},
			}
		}
		return mocks, entries
	}

	plainMocks, plainEntries := makeMocks(false)
	maskedMocks, maskedEntries := makeMocks(true)
	shapeKeyFn := func(*models.Mock) string { return "sqs:/own" }

	measureBuild := func(mocks []*models.Mock, ents map[*models.Mock][]ClearIDEntry) (uint64, int64, time.Duration, *wholeShapeSummaryIndex) {
		var buildCount atomic.Int64
		fn := func() { buildCount.Add(1) }
		prev := labelMaskRPMBuildHookForTest.Swap(&fn)
		defer labelMaskRPMBuildHookForTest.Store(prev)

		db := &rpmStoreRecordedDB{mocks: mocks, kind: kind}
		extract := func(m *models.Mock) []ClearIDEntry { return ents[m] }
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		start := time.Now()
		idx, noSrc, inc := buildWholeShapeRepeatSummariesWithShapeKeyStatus(db, kind, extract, shapeKeyFn)
		dur := time.Since(start)
		runtime.ReadMemStats(&after)
		if noSrc || inc || idx == nil {
			t.Fatalf("unexpected build status: idx=%v noSrc=%v inc=%v", idx != nil, noSrc, inc)
		}
		return after.Mallocs - before.Mallocs, buildCount.Load(), dur, idx
	}

	plainAllocs, plainBuilds, plainDur, _ := measureBuild(plainMocks, plainEntries)
	maskedAllocs, maskedBuilds, maskedDur, maskedIdx := measureBuild(maskedMocks, maskedEntries)
	var extraPerMock float64
	if maskedAllocs > plainAllocs {
		extraPerMock = float64(maskedAllocs-plainAllocs) / float64(totalMocks)
	}
	t.Logf("30k build: plain=%v (%d allocs, %d matchers) masked=%v (%d allocs, %d matchers) extraAllocsPerMock=%.2f",
		plainDur, plainAllocs, plainBuilds, maskedDur, maskedAllocs, maskedBuilds, extraPerMock)

	if plainBuilds != 0 {
		t.Fatalf("plain 30k recordings built %d matchers, want 0", plainBuilds)
	}
	if maskedBuilds != int64(len(labelLists)) {
		t.Fatalf("30k masked recordings with %d distinct label lists built %d matchers, want %d",
			len(labelLists), maskedBuilds, len(labelLists))
	}
	if extraPerMock > 2.0 {
		t.Fatalf("per-recording matcher overhead too high: extraAllocsPerMock=%.2f (plain=%d masked=%d across %d mocks), want <= 2.0",
			extraPerMock, plainAllocs, maskedAllocs, totalMocks)
	}

	// Verify the built shape summary keeps clear sibling customer_id with its
	// bare-ID exempt bit while unique masked email stays non-refusing (omitted
	// as trivial or pauseValsComplete=false).
	view, ok := maskedIdx.lookup("sqs:/own")
	if !ok {
		t.Fatalf("expected shape view for sqs:/own")
	}
	if emailSum, ok := view.lookup("body.email"); ok && emailSum.pauseValsComplete {
		t.Fatalf("body.email must remain marked masked (pauseValsComplete=false), got true")
	}
	custSum, ok := view.lookup("body.customer_id")
	if !ok {
		t.Fatalf("expected summary for body.customer_id")
	}
	if custSum.exemptKinds&maskedFieldHasBareID == 0 {
		t.Fatalf("body.customer_id must retain maskedFieldHasBareID exempt bit")
	}
	if !custSum.shouldRefuse() {
		t.Fatalf("body.customer_id must refuse repeating customer UUIDs")
	}
}

// TestLabelMaskRPMStore_ParityAgainstUncached verifies 100% parity between the
// shared per-label-list store (mockMayMaskFieldWithLabelStore) and building a
// fresh per-mock RequestPlaceMatcher (mockMayMaskFieldWithRPM) across all
// metadata, noise, redaction, and ReqBodyNoise combinations.
func TestLabelMaskRPMStore_ParityAgainstUncached(t *testing.T) {
	store := newLabelMaskRPMStore()

	mocks := []*models.Mock{
		{
			Name: "plain",
			Kind: models.Kind("SQS"),
		},
		{
			Name: "explicit_field_and_anchored_noise",
			Kind: models.Kind("SQS"),
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"keployPII":       "v1:aaa111",
					"keployPIIFields": "email: sqs.body.email",
				},
			},
			Noise: []string{"^fake-a@shop\\.test$", "^482$"},
		},
		{
			Name: "same_label_diff_hash_and_noise",
			Kind: models.Kind("SQS"),
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"keployPII":       "v1:bbb222",
					"keployPIIFields": "email: sqs.body.email",
				},
			},
			Noise: []string{"^fake-b@shop\\.test$"},
		},
		{
			Name: "bare_kind_label",
			Kind: models.Kind("SQS"),
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"keployPII":       "v1:ccc333",
					"keployPIIFields": "email: sqs",
				},
			},
		},
		{
			Name: "array_bracket_label",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"keployPII":       "v1:ddd444",
					"keployPIIFields": "email: items[].email",
				},
			},
		},
		{
			Name: "truncated_without_proof",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"keployPII":       "v1:eee555",
					"keployPIIFields": "email: body.email, and more",
				},
			},
		},
		{
			Name: "truncated_with_proof",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"keployPII":       "v1:fff666",
					"keployPIIFields": "email: body.email, and more",
					"keployPIINoise":  "1",
				},
			},
			Noise: []string{"^proof@shop\\.test$"},
		},
		{
			Name: "blanked_stamp",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{"keployPII": "blanked"},
			},
		},
		{
			Name: "unmasked_dropped",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{"keployPIIUnmasked": "request.body"},
			},
		},
		{
			Name: "redaction_no_proof",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{"keployRedaction": "v1"},
			},
		},
		{
			Name: "redaction_with_proof_and_ci_noise",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"keployRedaction": "v1",
					"keployPIINoise":  "1",
				},
			},
			Noise: []string{"(?i)^SecretToken99$"},
		},
		{
			Name:  "wildcard_noise_ignored",
			Kind:  models.HTTP,
			Noise: []string{"^.*$", "unanchored-val"},
		},
		{
			Name: "req_body_noise_only",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqBodyNoise: map[string][]string{"body.secret": {"s1"}},
			},
		},
	}

	places := []struct {
		field string
		val   string
	}{
		{"body.email", "fake-a@shop.test"},
		{"body.email", "fake-b@shop.test"},
		{"body.email", "other@shop.test"},
		{"body.customer_id", "cust-12345"},
		{"body.note", "contact=fake-a@shop.test;ok"},
		{"body.order_num", "1048213"},
		{"body.cvv_note", "cvv=482;ok"},
		{"body.token", "secrettoken99"},
		{"body.token_wrap", "hdr=secrettoken99;end"},
		{"body.unanchored", "unanchored-val"},
		{"body.items[].email", "x@y.com"},
		{"body.secret", "anything"},
		{"body.any", "KEPLOY_REDACTED"},
	}

	for _, m := range mocks {
		uncachedRPM := mocknoise.NewRequestPlaceMatcherWithOptions(m, mocknoise.RequestPlaceMatcherOptions{
			IgnoreMockNoise: true,
		})
		var fullRPM *mocknoise.RequestPlaceMatcher
		if mocknoise.HasMaskedRequestValues(m) {
			fullRPM = mocknoise.NewRequestPlaceMatcher(m)
		}
		getFallback := func() *mocknoise.RequestPlaceMatcher { return fullRPM }
		for _, p := range places {
			want := mockMayMaskFieldWithRPM(m, uncachedRPM, p.field, p.val)
			got := mockMayMaskFieldWithLabelStore(m, store, p.field, p.val)
			if got != want {
				t.Fatalf("mayMask parity mismatch on mock=%q field=%q val=%q: store=%v uncached=%v",
					m.Name, p.field, p.val, got, want)
			}
			wantCR := fullRPM != nil && fullRPM.IsPlaceMasked(p.field, p.val)
			gotCR := clearRestPlaceMaskedWithLabelStore(m, store, getFallback, p.field, p.val)
			if gotCR != wantCR {
				t.Fatalf("clearRest parity mismatch on mock=%q field=%q val=%q: store=%v uncached=%v",
					m.Name, p.field, p.val, gotCR, wantCR)
			}
		}
	}

	// Two mocks sharing "email: sqs.body.email" with different v1:<hash> and
	// different Mock.Noise must share one entry in store.
	if store.builds > 9 {
		t.Fatalf("expected shared label-list builds <= 9, got %d", store.builds)
	}
}

// TestLabelMaskRPMStore_CaseInsensitiveZeroAllocAndMSSQLPrefix_S1S2S3 verifies:
//   - S1: (?i)^...$ anchored literals match exact and word-bounded compound
//     spans (ASCII and Unicode) with 0 heap allocations on ASCII inputs and no
//     NoiseChecker/regex cache thrash.
//   - S2: hoisted newClearRestPlaceMaskedChecker handles whole-request unclear
//     and multi-entry recordings identically to uncached RequestPlaceMatcher.
//   - S3: Kind "MSSQL" strips "mssql." prefix (never mis-mapped to "sqlserver.").
func TestLabelMaskRPMStore_CaseInsensitiveZeroAllocAndMSSQLPrefix_S1S2S3(t *testing.T) {
	// S1: ASCII case-insensitive exact + compound + boundary safety + 0 allocs.
	ciPatterns := []string{"(?i)^SecretToken99$", "(?i)^482$"}
	if !mocknoise.MatchesAnchoredNoiseLiterals(ciPatterns, "secrettoken99") {
		t.Fatalf("expected (?i) exact match")
	}
	if !mocknoise.MatchesAnchoredNoiseLiterals(ciPatterns, "hdr=SECRETTOKEN99;ok") {
		t.Fatalf("expected (?i) compound bounded match")
	}
	if mocknoise.MatchesAnchoredNoiseLiterals(ciPatterns, "order1048213") {
		t.Fatalf("(?i)^482$ must not match inside order1048213")
	}
	if !mocknoise.MatchesAnchoredNoiseLiterals([]string{"(?i)^Caf\u00e9$"}, "prefix=CAF\u00c9;end") {
		t.Fatalf("expected (?i) Unicode compound bounded match")
	}
	allocs := testing.AllocsPerRun(200, func() {
		_ = mocknoise.MatchesAnchoredNoiseLiterals(ciPatterns, "hdr=SECRETTOKEN99;ok")
		_ = mocknoise.MatchesAnchoredNoiseLiterals(ciPatterns, "order1048213")
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs/run for ASCII (?i)^...$ literals, got %.2f", allocs)
	}

	// S3: MSSQL mock kind must strip "mssql." prefix so mssql.body.email matches body.email.
	mssqlMock := &models.Mock{
		Kind: models.Kind("MSSQL"),
		Name: "mssql-1",
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"keployPII":       "v1:mssql1",
				"keployPIIFields": "email: mssql.body.email",
			},
		},
	}
	store := newLabelMaskRPMStore()
	if !mockMayMaskFieldWithLabelStore(mssqlMock, store, "body.email", "fake@shop.test") {
		t.Fatalf("MSSQL mock must mask body.email listed as mssql.body.email")
	}
	if mockMayMaskFieldWithLabelStore(mssqlMock, store, "body.customer_id", "cust-1") {
		t.Fatalf("MSSQL mock must not mask unlisted body.customer_id")
	}
	uncachedMSSQL := mocknoise.NewRequestPlaceMatcher(mssqlMock)
	if !uncachedMSSQL.IsPlaceMasked("body.email", "fake@shop.test") {
		t.Fatalf("uncached MSSQL RequestPlaceMatcher must mask body.email listed as mssql.body.email")
	}

	// S2: hoisted checker produces identical clear-rest hash as uncached prepareClearRestForMock.
	entries := make([]ClearIDEntry, 64)
	entries[0] = ClearIDEntry{Field: "body.email", Value: "fake-a@shop.test"}
	entries[1] = ClearIDEntry{Field: "body.customer_id", Value: "cust-alpha"}
	for i := 2; i < len(entries); i++ {
		entries[i] = ClearIDEntry{Field: fmt.Sprintf("body.f%d", i), Value: fmt.Sprintf("val-%d", i)}
	}
	m := &models.Mock{
		Kind: models.Kind("SQS"),
		Name: "sqs-hoist",
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"keployPII":       "v1:hoist1",
				"keployPIIFields": "email: sqs.body.email",
			},
		},
		Noise: []string{"^fake-a@shop\\.test$"},
	}
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	uncachedCR := prepareClearRestForMock(m, mocknoise.NewRequestPlaceMatcher(m), entries, now)
	check, allMasked := newClearRestPlaceMaskedChecker(m, store, func() *mocknoise.RequestPlaceMatcher {
		t.Fatalf("fallback RPM must not be built for anchored-literal SQS mock")
		return nil
	})
	if allMasked {
		t.Fatalf("expected allMasked=false for non-blanked mock")
	}
	hoistedCR := prepareClearRestForMockWithCheck(m, check, entries, now)
	hWant, okWant := uncachedCR.hashExcluding("body.f2")
	hGot, okGot := hoistedCR.hashExcluding("body.f2")
	if okGot != okWant || hGot != hWant {
		t.Fatalf("hoisted clearRest hash mismatch: got (%v,%v) want (%v,%v)", hGot, okGot, hWant, okWant)
	}
}

// TestLabelMaskRPMStore_RegisteredDetectorParity_B1 verifies 100% parity
// between the shared per-label-list store and uncached RequestPlaceMatcher
// when a process-wide MaskedValueDetector is registered, including the
// keployRedaction + non-empty keployPIIFields + anchored Mock.Noise case
// (both mockMayMaskFieldWithLabelStore and clearRestPlaceMaskedWithLabelStore).
func TestLabelMaskRPMStore_RegisteredDetectorParity_B1(t *testing.T) {
	mocknoise.RegisterMaskedValueDetector(func(_ *models.Mock, _, recVal, _ string) (string, bool) {
		if recVal == "alice@real.com" {
			return "email", true
		}
		return "", false
	})
	defer mocknoise.RegisterMaskedValueDetector(nil)

	store := newLabelMaskRPMStore()
	mocks := []*models.Mock{
		{
			Name: "redaction_nonempty_piifields_with_anchored_noise",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"keployRedaction": "v1",
					"keployPIIFields": "email: body.email",
					"keployPIINoise":  "1",
				},
			},
			Noise: []string{"^redacted-secret$"},
		},
		{
			Name: "redaction_comma_piifields_with_anchored_noise",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"keployRedaction": "v1",
					"keployPIIFields": ",",
				},
			},
			Noise: []string{"^redacted-secret$"},
		},
		{
			Name: "redaction_nonempty_piifields_without_noise",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"keployRedaction": "v1",
					"keployPIIFields": "email: body.email",
				},
			},
		},
		{
			Name: "redaction_empty_piifields_with_nonliteral_regex_noise",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"keployRedaction": "v1",
					"keployPIINoise":  "1",
				},
			},
			Noise: []string{"^secret-[0-9]+$"},
		},
		{
			Name: "redaction_empty_piifields_with_anchored_noise",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"keployRedaction": "v1",
				},
			},
			Noise: []string{"^redacted-secret$"},
		},
		{
			Name: "redaction_empty_piifields_without_noise",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"keployRedaction": "v1",
				},
			},
		},
	}

	places := []struct {
		field string
		val   string
	}{
		{"body.note", "alice@real.com"},
		{"body.email", "fake@shop.test"},
		{"body.secret", "redacted-secret"},
		{"body.customer_id", "cust-123"},
	}

	for _, m := range mocks {
		uncachedRPM := mocknoise.NewRequestPlaceMatcherWithOptions(m, mocknoise.RequestPlaceMatcherOptions{
			IgnoreMockNoise: true,
		})
		var fullRPM *mocknoise.RequestPlaceMatcher
		if mocknoise.HasMaskedRequestValues(m) {
			fullRPM = mocknoise.NewRequestPlaceMatcher(m)
		}
		getFallback := func() *mocknoise.RequestPlaceMatcher { return fullRPM }
		for _, p := range places {
			want := mockMayMaskFieldWithRPM(m, uncachedRPM, p.field, p.val)
			got := mockMayMaskFieldWithLabelStore(m, store, p.field, p.val)
			if got != want {
				t.Fatalf("detector mayMask parity mismatch on mock=%q field=%q val=%q: store=%v uncached=%v",
					m.Name, p.field, p.val, got, want)
			}
			wantCR := fullRPM != nil && fullRPM.IsPlaceMasked(p.field, p.val)
			gotCR := clearRestPlaceMaskedWithLabelStore(m, store, getFallback, p.field, p.val)
			if gotCR != wantCR {
				t.Fatalf("detector clearRest parity mismatch on mock=%q field=%q val=%q: store=%v uncached=%v",
					m.Name, p.field, p.val, gotCR, wantCR)
			}
		}
	}
}

// TestLabelMaskRPMStore_ConcurrentBuildersRace verifies that concurrent
// whole-shape builds each own their own build-local store cleanly under -race.
func TestLabelMaskRPMStore_ConcurrentBuildersRace(t *testing.T) {
	kind := models.Kind("SQS")
	baseTime := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	mocks := make([]*models.Mock, 300)
	entries := make(map[*models.Mock][]ClearIDEntry, 300)
	labels := []string{"email: sqs.body.email", "email: sqs", "phone: sqs.body.phone"}
	for i := 0; i < 300; i++ {
		m := &models.Mock{
			Kind: kind,
			Name: fmt.Sprintf("m-%d", i),
			Spec: models.MockSpec{
				ReqTimestampMock: baseTime.Add(time.Duration(i) * time.Millisecond),
				Metadata: map[string]string{
					"keployPII":       fmt.Sprintf("v1:%x", i),
					"keployPIIFields": labels[i%3],
				},
			},
			Noise: []string{fmt.Sprintf("^m%d@shop\\.test$", i)},
		}
		mocks[i] = m
		entries[m] = []ClearIDEntry{
			{Field: "body.customer_id", Value: fmt.Sprintf("aaaaaaaa-bbbb-4ccc-8ddd-%012d", (i%20)+1)},
			{Field: "body.email", Value: fmt.Sprintf("m%d@shop.test", i)},
		}
	}
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			db := &rpmStoreRecordedDB{mocks: mocks, kind: kind}
			idx, noSrc, inc := buildWholeShapeRepeatSummariesWithShapeKeyStatus(
				db, kind,
				func(m *models.Mock) []ClearIDEntry { return entries[m] },
				func(*models.Mock) string { return "sqs:/own" },
			)
			if noSrc || inc || idx == nil {
				t.Errorf("unexpected build result: idx=%v noSrc=%v inc=%v", idx != nil, noSrc, inc)
			}
		}()
	}
	wg.Wait()
}
