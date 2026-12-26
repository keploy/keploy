package dynamicval

import (
	"testing"
	"time"
)

// TestMockReplay_EveryJudgeEntrypointRefuses verifies that when Options.MockReplay
// is true:
//   - MatchValueVerdict / MatchFieldValueVerdict / MatchValue / MatchFieldValue /
//     MatchValueWithReason / MatchDateArrayVerdict allow ONLY same-kind
//     app-minted structured IDs (UUID v1/v4/v6/v7, ULID, ObjectID, KSUID) and
//     same-kind app-minted timestamps (returning VerdictAppMinted), while
//     refusing changed ordinary values, mismatched kinds, deterministic UUIDs,
//     credential/login fields, known/earlier-answered values, IndexIncomplete,
//     and every VerdictUnclear case;
//   - all non-value relaxations (IsInboundPairMatch, direct MatchIDOrToken,
//     MatchHeader, MatchCredentialHeader, MatchURL, MatchQuery, RandomCode,
//     MatchTableNameVerdict, MatchDelimitedRoundedTimeBucket, direct
//     MatchTimestamp, SameClockDistance) remain refused;
//   - Options.MockReplay == false stays unchanged.
func TestMockReplay_EveryJudgeEntrypointRefuses(t *testing.T) {
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	now := recAt.Add(24 * time.Hour)

	inb := NewKnownSet()
	inb.AddInboundPair("550e8400-e29b-41d4-a716-446655440000", "660e8400-e29b-41d4-a716-446655440001")

	normalOpts := Options{
		RecordedAt:              recAt,
		Now:                     now,
		FieldName:               "request_id",
		IsInboundPair:           inb.HasInboundPair,
		LookupInboundLiveHashes: inb.LookupInboundLiveHashes,
		LookupInboundRecHashes:  inb.LookupInboundRecHashes,
		IsCredentialRotation:    func(_, _ string) bool { return true },
	}
	mockOpts := normalOpts
	mockOpts.MockReplay = true

	u1 := "550e8400-e29b-41d4-a716-446655440000"
	u2 := "660e8400-e29b-41d4-a716-446655440001"

	// 1. IsInboundPairMatch
	if !normalOpts.IsInboundPairMatch(u1, u2) {
		t.Fatal("normal IsInboundPairMatch = false, want true")
	}
	if mockOpts.IsInboundPairMatch(u1, u2) {
		t.Fatal("MockReplay IsInboundPairMatch = true, want false")
	}

	// 2. MatchValue / MatchFieldValue / MatchValueWithReason:
	//    same-kind app-minted UUID & timestamp pass; ordinary values, mismatched
	//    kinds, deterministic UUID v5, credential fields, known values, and
	//    IndexIncomplete are refused.
	ts1 := "2026-12-26T10:00:00Z"
	ts2 := "2026-12-27T10:00:00Z"
	sqlTs1 := "2026-12-26 10:00:00"
	sqlTs2 := "2026-12-27 10:00:00"
	if _, ok := MatchValue(u1, u2, normalOpts); !ok {
		t.Fatal("normal MatchValue(UUID) = false, want true")
	}
	if k, ok := MatchValue(u1, u2, mockOpts); !ok || k != KindUUID {
		t.Fatalf("MockReplay MatchValue(UUID) = (%s,%v), want (uuid,true)", k, ok)
	}
	if k, ok := MatchFieldValue("id", u1, u2, mockOpts); !ok || k != KindUUID {
		t.Fatalf("MockReplay MatchFieldValue(UUID) = (%s,%v), want (uuid,true)", k, ok)
	}
	if k, ok, _ := MatchValueWithReason(ts1, ts2, mockOpts); !ok || k != KindTimestamp {
		t.Fatalf("MockReplay MatchValueWithReason(timestamp) = (%s,%v), want (timestamp,true)", k, ok)
	}
	if k, ok := MatchFieldValue("created_at", sqlTs1, sqlTs2, mockOpts); !ok || k != KindTimestamp {
		t.Fatalf("MockReplay MatchFieldValue(SQL timestamp) = (%s,%v), want (timestamp,true)", k, ok)
	}
	if k, ok := MatchFieldValue("id", "ord_"+u1, "ord_"+u2, mockOpts); !ok || k != KindPrefixedID {
		t.Fatalf("MockReplay MatchFieldValue(prefixed UUID) = (%s,%v), want (prefixed_id,true)", k, ok)
	}
	if _, ok := MatchFieldValue("item", "book", "pen", mockOpts); ok {
		t.Fatal("MockReplay MatchFieldValue(ordinary book->pen) = true, want false")
	}
	if _, ok := MatchFieldValue("item", "book", u2, mockOpts); ok {
		t.Fatal("MockReplay MatchFieldValue(mismatched book->UUID) = true, want false")
	}
	if _, ok := MatchFieldValue("id", u1, ts2, mockOpts); ok {
		t.Fatal("MockReplay MatchFieldValue(mismatched UUID->timestamp) = true, want false")
	}
	if _, ok := MatchFieldValue("authorization", u1, u2, mockOpts); ok {
		t.Fatal("MockReplay MatchFieldValue(credential field UUID) = true, want false")
	}
	if _, ok := MatchFieldValue("password", u1, u2, mockOpts); ok {
		t.Fatal("MockReplay MatchFieldValue(password field UUID) = true, want false")
	}
	if _, ok := MatchFieldValue("id", "a3bb189e-8bf9-5888-9912-ace4e6543002", "b3bb189e-8bf9-5888-9912-ace4e6543003", mockOpts); ok {
		t.Fatal("MockReplay MatchFieldValue(deterministic UUID v5) = true, want false")
	}
	incompMockOpts := mockOpts
	incompMockOpts.IndexIncomplete = true
	if _, ok := MatchValue(u1, u2, incompMockOpts); ok {
		t.Fatal("MockReplay MatchValue(UUID, IndexIncomplete) = true, want false")
	}
	knownMockOpts := mockOpts
	knownMockOpts.IsKnownValue = func(v string) bool { return v == u1 || v == u2 }
	if _, ok := MatchValue(u1, u2, knownMockOpts); ok {
		t.Fatal("MockReplay MatchValue(known UUID) = true, want false")
	}

	// 3. MatchValueVerdict / MatchFieldValueVerdict:
	//    same-kind UUID & timestamp return VerdictAppMinted; ordinary values,
	//    mismatched kinds, credentials, and ALL VerdictUnclear cases return VerdictDifferent.
	if v, _, _ := MatchValueVerdict(u1, u2, normalOpts); v != VerdictAppMinted {
		t.Fatalf("normal MatchValueVerdict(UUID) = %s, want app_minted", v)
	}
	if v, k, _ := MatchValueVerdict(u1, u2, mockOpts); v != VerdictAppMinted || k != KindUUID {
		t.Fatalf("MockReplay MatchValueVerdict(UUID) = (%s,%s), want (app_minted,uuid)", v, k)
	}
	if v, k, _ := MatchFieldValueVerdict("created_at", sqlTs1, sqlTs2, mockOpts); v != VerdictAppMinted || k != KindTimestamp {
		t.Fatalf("MockReplay MatchFieldValueVerdict(SQL ts) = (%s,%s), want (app_minted,timestamp)", v, k)
	}
	if v, k, _ := MatchFieldValueVerdict("item", "book", "pen", mockOpts); v != VerdictDifferent || k != KindNone {
		t.Fatalf("MockReplay MatchFieldValueVerdict(book->pen) = (%s,%s), want (different,)", v, k)
	}
	if v, k, _ := MatchFieldValueVerdict("ids", "1,2,3", "3,2,1", mockOpts); v != VerdictDifferent || k != KindNone {
		t.Fatalf("MockReplay MatchFieldValueVerdict(reordered) = (%s,%s), want (different,)", v, k)
	}
	if v, k, _ := MatchFieldValueVerdict("token", "a8f3c9d1e4b27056a1c2d3e4f5061728", "9b4e1a7c2d6f8035b2c3d4e5f6071829", mockOpts); v != VerdictDifferent || k != KindNone {
		t.Fatalf("MockReplay MatchFieldValueVerdict(opaque token) = (%s,%s), want (different,)", v, k)
	}

	// 4. MatchIDOrToken
	if _, ok := MatchIDOrToken(u1, u2, normalOpts); !ok {
		t.Fatal("normal MatchIDOrToken(UUID) = false, want true")
	}
	if _, ok := MatchIDOrToken(u1, u2, mockOpts); ok {
		t.Fatal("MockReplay MatchIDOrToken(UUID) = true, want false")
	}

	// 5. MatchHeader & MatchCredentialHeader
	if _, ok := MatchHeader("X-Request-Id", u1, u2, normalOpts); !ok {
		t.Fatal("normal MatchHeader = false, want true")
	}
	if _, ok := MatchHeader("X-Request-Id", u1, u2, mockOpts); ok {
		t.Fatal("MockReplay MatchHeader = true, want false")
	}
	if !MatchCredentialHeader("Authorization", "Bearer a8f3c9d1e4b27056a1c2d3e4f5061728", "Bearer 9b4e1a7c2d6f8035b2c3d4e5f6071829", normalOpts) {
		t.Fatal("normal MatchCredentialHeader = false, want true")
	}
	if MatchCredentialHeader("Authorization", "Bearer a8f3c9d1e4b27056a1c2d3e4f5061728", "Bearer 9b4e1a7c2d6f8035b2c3d4e5f6071829", mockOpts) {
		t.Fatal("MockReplay MatchCredentialHeader = true, want false")
	}

	// 6. MatchDateArrayVerdict: today's ISO date array passes as VerdictAppMinted;
	//    non-today / unclear date array is refused.
	d1 := []any{float64(2026), float64(12), float64(26)}
	d2 := []any{float64(2026), float64(12), float64(27)}
	if v, _, _, matched := MatchDateArrayVerdict(d1, d2, normalOpts); !matched || v != VerdictAppMinted {
		t.Fatalf("normal MatchDateArrayVerdict = (%s, %v), want (app_minted, true)", v, matched)
	}
	if v, _, _, matched := MatchDateArrayVerdict(d1, d2, mockOpts); !matched || v != VerdictAppMinted {
		t.Fatalf("MockReplay MatchDateArrayVerdict(today) = (%s, %v), want (app_minted, true)", v, matched)
	}
	dOld1 := []any{float64(2026), float64(1), float64(5)}
	dOld2 := []any{float64(2026), float64(2), float64(6)}
	if v, _, _, matched := MatchDateArrayVerdict(dOld1, dOld2, mockOpts); !matched || v != VerdictDifferent {
		t.Fatalf("MockReplay MatchDateArrayVerdict(non-today) = (%s, %v), want (different, true)", v, matched)
	}

	// 7. MatchURL & MatchQuery
	url1 := "https://s3.amazonaws.com/b/k?X-Amz-Date=20261226T100000Z&X-Amz-Signature=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	url2 := "https://s3.amazonaws.com/b/k?X-Amz-Date=20261227T100000Z&X-Amz-Signature=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if _, ok := MatchURL(url1, url2, normalOpts); !ok {
		t.Fatal("normal MatchURL = false, want true")
	}
	if _, ok := MatchURL(url1, url2, mockOpts); ok {
		t.Fatal("MockReplay MatchURL = true, want false")
	}
	if _, ok := MatchQuery("X-Amz-Date=20261226T100000Z&X-Amz-Signature=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "X-Amz-Date=20261227T100000Z&X-Amz-Signature=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", mockOpts); ok {
		t.Fatal("MockReplay MatchQuery = true, want false")
	}

	// 8. RandomCodeColumn (direct + prepared)
	codes := []string{"K7P2QX", "M9R4TZ", "W3N8VB"}
	codeOpts := normalOpts
	codeOpts.FieldName = "code"
	codeMockOpts := codeOpts
	codeMockOpts.MockReplay = true
	if v, _ := MatchRandomCodeColumnVerdict(true, codes, "H5J6YC", codeOpts); v != VerdictUnclear {
		t.Fatalf("normal MatchRandomCodeColumnVerdict = %s, want unclear", v)
	}
	if v, _ := MatchRandomCodeColumnVerdict(true, codes, "H5J6YC", codeMockOpts); v != VerdictDifferent {
		t.Fatalf("MockReplay MatchRandomCodeColumnVerdict = %s, want different", v)
	}
	if prep := PrepareRandomCodeColumn(codes, codeMockOpts); prep.Valid() {
		t.Fatal("MockReplay PrepareRandomCodeColumn.Valid() = true, want false")
	}
	prepNormal := PrepareRandomCodeColumn(codes, codeOpts)
	if v, _ := prepNormal.MatchLive(true, "H5J6YC", codeMockOpts); v != VerdictDifferent {
		t.Fatalf("MockReplay MatchLive on pre-prepared column = %s, want different", v)
	}

	// 9. MatchTableNameVerdict & MatchDelimitedRoundedTimeBucket
	if v, _ := MatchTableNameVerdict("tmp_"+u1, "tmp_"+u2, normalOpts); v != VerdictAppMinted {
		t.Fatalf("normal MatchTableNameVerdict = %s, want app_minted", v)
	}
	if v, _ := MatchTableNameVerdict("tmp_"+u1, "tmp_"+u2, mockOpts); v != VerdictDifferent {
		t.Fatalf("MockReplay MatchTableNameVerdict = %s, want different", v)
	}
	if v, _ := MatchTableNameVerdict("orders", "orders", mockOpts); v != VerdictAppMinted {
		t.Fatalf("MockReplay MatchTableNameVerdict(equal) = %s, want app_minted", v)
	}
	if !MatchDelimitedRoundedTimeBucket("metrics_2026-12-26", "metrics_2026-12-27", normalOpts, true) {
		t.Fatal("normal MatchDelimitedRoundedTimeBucket = false, want true")
	}
	if MatchDelimitedRoundedTimeBucket("metrics_2026-12-26", "metrics_2026-12-27", mockOpts, true) {
		t.Fatal("MockReplay MatchDelimitedRoundedTimeBucket = true, want false")
	}

	// 10. MatchTimestamp & SameClockDistance
	if !MatchTimestamp("2026-12-26T10:00:00Z", "2026-12-27T10:00:00Z", normalOpts) {
		t.Fatal("normal MatchTimestamp = false, want true")
	}
	if MatchTimestamp("2026-12-26T10:00:00Z", "2026-12-27T10:00:00Z", mockOpts) {
		t.Fatal("MockReplay MatchTimestamp = true, want false")
	}
	if !SameClockDistance("2026-12-26", "2026-12-27", normalOpts) {
		t.Fatal("normal SameClockDistance = false, want true")
	}
	if SameClockDistance("2026-12-26", "2026-12-27", mockOpts) {
		t.Fatal("MockReplay SameClockDistance = true, want false")
	}
}
